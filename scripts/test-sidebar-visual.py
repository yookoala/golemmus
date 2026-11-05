#!/usr/bin/env python3
"""Compare sidebar pixels rendered by the real TUI in xterm under Xvfb."""

import argparse
import hashlib
import json
import os
import pathlib
import re
import select
import shlex
import shutil
import subprocess
import sys
import tempfile
import time

try:
    from PIL import Image, ImageChops, ImageDraw, __version__ as pillow_version
except ImportError as error:
    print(f"missing Pillow: {error}", file=sys.stderr)
    raise SystemExit(2)


ROOT = pathlib.Path(__file__).resolve().parents[1]
DEFAULT_GOLDENS = ROOT / "scripts" / "testdata" / "sidebar-visual"
RAW_ROOT = pathlib.Path("/tmp/opencode/sidebar-visual")
BACKGROUND = (28, 30, 36)
GEOMETRIES = ((162, 38), (100, 40))
TIMEOUT = 45
CAPTURE_PARAMETERS = {
    "command": ["tui", "--sim-stream", "--sim-seed", "42", "--sim-min-paragraphs", "1", "--sim-max-paragraphs", "1", "--sim-interval", "1ms", "Testing"],
    "idle_state": "Ready after observed Streaming",
    "stable_sidebar_frames": 3,
    "geometries": [[162, 38], [100, 40]],
    "required_background_rgb": list(BACKGROUND),
}
ANSI_RE = re.compile(r"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))")


class CaptureError(Exception):
    """The capture could not be trusted (missing tool, timeout, or bad env)."""


class ImageMismatch(Exception):
    """The rendered pixels differ from the approved fixture or contract."""


def run(args, env, timeout=10, check=True):
    try:
        result = subprocess.run(args, env=env, capture_output=True, text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise CaptureError(f"command failed or timed out: {args[0]}: {error}") from error
    if check and result.returncode:
        raise CaptureError(f"command exited {result.returncode}: {' '.join(map(str, args))}\n{result.stderr}")
    return result


def output(args, env=None):
    result = run(args, env or os.environ.copy(), timeout=5, check=False)
    return (result.stdout + result.stderr).strip()


def package_version(binary):
    path = shutil.which(binary)
    if not path:
        return "missing"
    try:
        if shutil.which("rpm"):
            result = subprocess.run(
                ["rpm", "-qf", path, "--qf", "%{NAME}-%{VERSION}-%{RELEASE}"],
                capture_output=True, text=True, timeout=5,
            )
            if result.returncode == 0:
                return result.stdout.strip()
        if shutil.which("dpkg-query"):
            result = subprocess.run(["dpkg-query", "-S", path], capture_output=True, text=True, timeout=5)
            if result.returncode == 0:
                package = result.stdout.split(":", 1)[0]
                version = subprocess.run(
                    ["dpkg-query", "-W", "-f=${Version}", package],
                    capture_output=True, text=True, timeout=5,
                )
                if version.returncode == 0:
                    return f"{package}-{version.stdout.strip()}"
    except (OSError, subprocess.TimeoutExpired) as error:
        return f"package-version-error:{error}"
    return "package-version-unavailable"


def environment_info():
    tools = {name: shutil.which(name) for name in ("Xvfb", "xterm", "scrot", "xdotool", "fc-match", "infocmp")}
    missing = [name for name, path in tools.items() if not path]
    if missing:
        raise CaptureError("missing required graphical test tools: " + ", ".join(missing))
    font = output(["fc-match", "-f", "%{family[0]}|%{style[0]}|%{file}\n", "DejaVu Sans Mono"])
    if not font.startswith("DejaVu Sans Mono|"):
        raise CaptureError(f"font fallback is not DejaVu Sans Mono: {font}")
    run(["infocmp", "xterm-direct"], os.environ.copy(), timeout=5)
    return {
        "tools": {
            "Xvfb": package_version("Xvfb"),
            "xterm": output(["xterm", "-version"]).splitlines()[0],
            "scrot": output(["scrot", "--version"]).splitlines()[0],
            "xdotool": output(["xdotool", "version"]).splitlines()[0],
        },
        "python": sys.version.split()[0],
        "pillow": pillow_version,
        "font_match": font,
        "font": "DejaVu Sans Mono, 14pt",
        "font_fallback": font.split("|", 1)[0],
        "dpi": 100,
        "cursor_blink": False,
        "xterm_border_pixels": 0,
        "scrollbar": False,
        "locale": "C.UTF-8",
        "terminfo": "xterm-direct",
        "child_term": "xterm-direct",
        "child_colorterm": "truecolor",
        "terminal_background": "#0B1014",
        "terminal_foreground": "#E2E8F0",
        "xvfb_screen": "2560x1800x24",
    }


def make_xvfb(env, artifacts):
    read_fd, write_fd = os.pipe()
    log = (artifacts / "xvfb.log").open("w")
    try:
        process = subprocess.Popen(
            ["Xvfb", "-displayfd", str(write_fd), "-screen", "0", "2560x1800x24", "-dpi", "100", "-nolisten", "tcp"],
            pass_fds=(write_fd,), stdout=log, stderr=subprocess.STDOUT,
        )
    except OSError as error:
        os.close(read_fd)
        os.close(write_fd)
        log.close()
        raise CaptureError(f"could not start Xvfb: {error}") from error
    os.close(write_fd)
    ready, _, _ = select.select([read_fd], [], [], 10)
    if not ready:
        os.close(read_fd)
        stop_process(process)
        log.close()
        raise CaptureError("Xvfb did not allocate a private display within 10 seconds")
    with os.fdopen(read_fd) as stream:
        display_number = stream.readline().strip()
    if not display_number:
        stop_process(process)
        log.close()
        raise CaptureError("Xvfb returned an empty display number")
    env["DISPLAY"] = ":" + display_number
    return process, log


def window_geometry(window, env):
    values = {}
    for line in run(["xdotool", "getwindowgeometry", "--shell", window], env).stdout.splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            values[key] = value
    try:
        return int(values["WIDTH"]), int(values["HEIGHT"])
    except (KeyError, ValueError) as error:
        raise CaptureError(f"could not measure xterm client rectangle: {values}") from error


def pty_size(tty_path, env):
    result = run(["stty", "-F", tty_path, "size"], env)
    try:
        rows, columns = map(int, result.stdout.split())
        return columns, rows
    except (ValueError, TypeError) as error:
        raise CaptureError(f"could not parse PTY size: {result.stdout!r}") from error


def wait_for_pty(tty_path, geometry, env, timeout=10):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            last = pty_size(tty_path, env)
        except CaptureError:
            time.sleep(0.1)
            continue
        if last == geometry:
            return last
        time.sleep(0.1)
    raise CaptureError(f"PTY did not reach {geometry[0]}x{geometry[1]}; last size was {last}")


def wait_for_state(log_path, xterm, wanted, timeout=TIMEOUT):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if xterm.poll() is not None:
            raise CaptureError(f"xterm exited before the TUI reached {wanted}")
        try:
            text = ANSI_RE.sub("", log_path.read_text(errors="replace"))
        except FileNotFoundError:
            text = ""
        streaming = text.rfind("Streaming")
        ready = text.rfind("Ready")
        if wanted == "streaming" and streaming >= 0:
            return text
        if wanted == "ready-after-streaming" and streaming >= 0 and ready > streaming:
            return text
        time.sleep(0.1)
    raise CaptureError(f"timed out waiting for TUI state {wanted}; log: {log_path}")


def screenshot(window, path, env):
    run(["scrot", "-o", "-w", window, str(path)], env, timeout=10)
    try:
        with Image.open(path) as image:
            return image.convert("RGB")
    except OSError as error:
        raise CaptureError(f"scrot produced an invalid image {path}: {error}") from error


def sidebar_columns(columns):
    reserved = min(32, max(22, columns // 4))
    if reserved > columns - 1:
        reserved = max(1, columns // 3)
    return reserved


def crop_sidebar(full, columns, rows, requested, client_size):
    width, height = full.size
    if width % columns or height % rows:
        raise CaptureError(f"window image {width}x{height} is not divisible by measured PTY {columns}x{rows}")
    cell_width, cell_height = width // columns, height // rows
    if cell_width <= 0 or cell_height <= 0:
        raise CaptureError(f"invalid measured terminal cell size {cell_width}x{cell_height}")
    reserved = sidebar_columns(columns)
    left = (columns - reserved) * cell_width
    crop = full.crop((left, 0, width, height))
    metrics = {
        "requested_columns": requested[0],
        "requested_rows": requested[1],
        "actual_columns": columns,
        "actual_rows": rows,
        "sidebar_columns": reserved,
        "cell_width": cell_width,
        "cell_height": cell_height,
        "full_size": [width, height],
        "xterm_client_rect": list(client_size),
        "sidebar_size": list(crop.size),
    }
    return crop, metrics


def require_background(sidebar, metrics):
    cell_width, cell_height = metrics["cell_width"], metrics["cell_height"]
    columns, rows = metrics["sidebar_columns"], metrics["actual_rows"]
    regions = [
        (0, 0, sidebar.width, cell_height),
        (0, (rows - 1) * cell_height, sidebar.width, sidebar.height),
        (0, 0, 2 * cell_width, sidebar.height),
        ((columns - 2) * cell_width, 0, sidebar.width, sidebar.height),
    ]
    # Blank separators are part of the full-height surface, not transparent gaps.
    for row in (2, 5, 8, 11, 14, 17, 20, 23):
        if row < rows:
            regions.append((0, row * cell_height, sidebar.width, (row + 1) * cell_height))
    for region in regions:
        if sidebar.crop(region).getextrema() != ((BACKGROUND[0], BACKGROUND[0]), (BACKGROUND[1], BACKGROUND[1]), (BACKGROUND[2], BACKGROUND[2])):
            raise ImageMismatch(f"sidebar padding/separator region is not exact RGB {BACKGROUND}: {region}")


def capture_stable(window, tty_path, geometry, env, artifacts, stem):
    wait_for_pty(tty_path, geometry, env)
    previous = None
    stable = 0
    deadline = time.monotonic() + 15
    full_path = artifacts / f"{stem}-full.png"
    sidebar_path = artifacts / f"{stem}-sidebar.png"
    while time.monotonic() < deadline:
        sample_path = artifacts / ".sidebar-sample.png"
        full = screenshot(window, sample_path, env)
        columns, rows = pty_size(tty_path, env)
        client_size = window_geometry(window, env)
        if full.size != client_size:
            raise CaptureError(f"scrot size {full.size} differs from measured xterm client rectangle {client_size}")
        sidebar, metrics = crop_sidebar(full, columns, rows, geometry, client_size)
        if previous is not None and ImageChops.difference(previous, sidebar).getbbox() is None:
            stable += 1
        else:
            stable = 1
        previous = sidebar.copy()
        if stable >= 3:
            full.save(full_path)
            sidebar.save(sidebar_path)
            sample_path.unlink(missing_ok=True)
            return sidebar, metrics, full_path, sidebar_path
        time.sleep(0.15)
    raise CaptureError(f"sidebar did not produce three identical captures for {geometry[0]}x{geometry[1]}")


def write_difference(actual, expected, path):
    diff = ImageChops.difference(actual, expected)
    highlight = actual.copy()
    pixels = diff.load()
    draw = ImageDraw.Draw(highlight)
    for y in range(diff.height):
        for x in range(diff.width):
            if pixels[x, y] != (0, 0, 0):
                draw.point((x, y), fill=(255, 0, 80))
    highlight.save(path)
    return diff.getbbox()


def compare_or_update(name, sidebar, golden_dir, update, artifacts):
    expected_path = golden_dir / f"idle-{name}.png"
    expected_copy = artifacts / f"expected-{name}.png"
    actual_copy = artifacts / f"actual-{name}.png"
    diff_path = artifacts / f"difference-{name}.png"
    sidebar.save(actual_copy)
    if update:
        golden_dir.mkdir(parents=True, exist_ok=True)
        sidebar.save(expected_path)
        print(f"updated golden: {expected_path}")
        return
    if not expected_path.is_file():
        raise CaptureError(f"missing reviewed golden: {expected_path}; use --update only for intentional review")
    with Image.open(expected_path) as image:
        expected = image.convert("RGB")
    expected.save(expected_copy)
    if expected.size != sidebar.size:
        raise ImageMismatch(f"{name} size differs: actual {sidebar.size}, expected {expected.size}")
    if ImageChops.difference(sidebar, expected).getbbox() is not None:
        bbox = write_difference(sidebar, expected, diff_path)
        raise ImageMismatch(f"{name} differs from golden at pixel bounds {bbox}; actual={actual_copy}, expected={expected_copy}, diff={diff_path}")


def start_xterm(binary, env, artifacts):
    home = pathlib.Path(env["HOME"])
    pty_path = artifacts / "pty-name.txt"
    pty_size_path = artifacts / "pty-initial-size.txt"
    child_env_path = artifacts / "child-environment.txt"
    log_path = artifacts / "xterm-output.log"
    command = (
        f"stty size > {shlex.quote(str(pty_size_path))}; "
        f"tty > {shlex.quote(str(pty_path))}; "
        "export COLORTERM=truecolor; "
        f"printf '%s\\n' \"$TERM\" \"$COLORTERM\" > {shlex.quote(str(child_env_path))}; "
        f"exec {shlex.quote(str(binary))} tui --sim-stream --sim-seed 42 "
        "--sim-min-paragraphs 1 --sim-max-paragraphs 1 --sim-interval 1ms Testing"
    )
    stdout_log = (artifacts / "xterm-launch.log").open("w")
    try:
        xterm = subprocess.Popen(
            ["xterm", "-title", "golemmus-sidebar-test", "-fa", "DejaVu Sans Mono", "-fs", "14",
             "-geometry", "162x38+0+0", "+sb", "-b", "0", "-bg", "#0B1014", "-fg", "#E2E8F0",
             "-xrm", "XTerm*cursorBlink: false", "-tn", "xterm-direct", "-l", "-lf", str(log_path),
             "-e", "/bin/sh", "-c", command],
            env=env, stdout=stdout_log, stderr=subprocess.STDOUT,
        )
    finally:
        stdout_log.close()
    try:
        result = run(["xdotool", "search", "--sync", "--onlyvisible", "--name", "^golemmus-sidebar-test$"], env, timeout=15)
        window = result.stdout.splitlines()[0]
    except (CaptureError, IndexError) as error:
        stop_process(xterm)
        raise CaptureError(f"could not find the xterm client window: {error}") from error
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline and (not pty_path.is_file() or not pty_size_path.is_file()):
        time.sleep(0.05)
    if not pty_path.is_file() or not pty_size_path.is_file():
        stop_process(xterm)
        raise CaptureError(f"xterm child did not create PTY observations under {home}")
    return xterm, window, pty_path.read_text().strip(), log_path


def stop_process(process):
    if process is None or process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


def run_capture(args):
    binary = pathlib.Path(args.binary).resolve()
    if not args.binary.startswith("/") or not binary.is_file() or not os.access(binary, os.X_OK):
        raise CaptureError(f"--binary must be an executable absolute path: {args.binary}")
    artifacts = pathlib.Path(args.artifacts).resolve()
    artifacts.mkdir(parents=True, exist_ok=True)
    golden_dir = pathlib.Path(args.golden_dir).resolve() if args.golden_dir else DEFAULT_GOLDENS
    environment = environment_info()
    env_path = golden_dir / "environment.json"
    expected_environment = None
    if not args.update:
        if not env_path.is_file():
            raise CaptureError(f"missing environment metadata {env_path}; create fixtures explicitly with --update")
        expected_environment = json.loads(env_path.read_text())
        if expected_environment.get("environment") != environment:
            raise CaptureError(f"capture environment does not match {env_path}; use the pinned emulator/font/tools or review a new --update")
        if expected_environment.get("capture") != CAPTURE_PARAMETERS:
            raise CaptureError(f"capture parameters differ from {env_path}; use the pinned command/geometries or review a new --update")

    RAW_ROOT.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="sidebar-cli-", dir=RAW_ROOT) as temp:
        temp = pathlib.Path(temp)
        child_env = os.environ.copy()
        for key in ("DISPLAY", "FREETYPE_PROPERTIES", "FONTCONFIG_FILE", "FONTCONFIG_PATH"):
            child_env.pop(key, None)
        child_env.update({
            "HOME": str(temp / "home"),
            "XDG_CONFIG_HOME": str(temp / "config"),
            "XDG_DATA_HOME": str(temp / "data"),
            "XDG_CACHE_HOME": str(temp / "cache"),
            "XDG_STATE_HOME": str(temp / "state"),
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
            "TERM": "xterm-direct",
        })
        for key in ("home", "config", "data", "cache", "state"):
            (temp / key).mkdir()
        xvfb = xterm = None
        window = None
        xvfb_log = None
        manifest = {
            "binary": str(binary),
            "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
            "command": [str(binary), "tui", "--sim-stream", "--sim-seed", "42", "--sim-min-paragraphs", "1", "--sim-max-paragraphs", "1", "--sim-interval", "1ms", "Testing"],
            "environment": environment,
            "capture_parameters": CAPTURE_PARAMETERS,
            "captures": {},
            "artifacts": str(artifacts),
        }
        try:
            xvfb, xvfb_log = make_xvfb(child_env, artifacts)
            xterm, window, tty_path, output_log = start_xterm(binary, child_env, artifacts)
            initial = wait_for_pty(tty_path, GEOMETRIES[0], child_env)
            if initial != GEOMETRIES[0]:
                raise CaptureError(f"initial PTY size is {initial}, expected {GEOMETRIES[0]}")
            streaming_log = wait_for_state(output_log, xterm, "streaming")
            child_settings = (artifacts / "child-environment.txt").read_text().splitlines()
            if child_settings != ["xterm-direct", "truecolor"]:
                raise CaptureError(f"xterm child did not receive xterm-direct truecolor: {child_settings}")
            terminal_log = output_log.read_text(errors="replace")
            if "38;2;" not in terminal_log or "48;2;28;30;36" not in terminal_log:
                raise CaptureError("TUI did not emit visible true-colour foreground and sidebar background SGR")
            manifest["streaming_observed"] = {
                "status": "Streaming observed in xterm output log",
                "pty": list(initial),
                "output_log": str(output_log),
                "log_contains_truecolor": True,
                "status_offset": streaming_log.rfind("Streaming"),
            }
            manifest["child_environment"] = {"TERM": child_settings[0], "COLORTERM": child_settings[1]}
            wait_for_state(output_log, xterm, "ready-after-streaming")

            metrics_by_geometry = {}
            for index, (columns, rows) in enumerate(GEOMETRIES):
                if index:
                    run(["xdotool", "windowsize", "--usehints", window, str(columns), str(rows)], child_env)
                    wait_for_pty(tty_path, (columns, rows), child_env)
                name = f"{columns}x{rows}"
                sidebar, metrics, full_path, sidebar_path = capture_stable(
                    window, tty_path, (columns, rows), child_env, artifacts, f"idle-{name}"
                )
                metrics_by_geometry[name] = metrics
                if expected_environment:
                    expected_metrics = expected_environment.get("metrics", {}).get(name)
                    if expected_metrics != metrics:
                        raise CaptureError(f"measured terminal cells/PTY geometry differ for {name}; expected={expected_metrics}, actual={metrics}")
                manifest["captures"][name] = {
                    "state": "idle / Ready after Streaming",
                    "full_png": str(full_path),
                    "sidebar_png": str(sidebar_path),
                    "metrics": metrics,
                }
                try:
                    require_background(sidebar, metrics)
                except ImageMismatch:
                    expected_path = golden_dir / f"idle-{name}.png"
                    if expected_path.is_file():
                        with Image.open(expected_path) as image:
                            expected = image.convert("RGB")
                        if expected.size == sidebar.size:
                            write_difference(sidebar, expected, artifacts / f"difference-{name}.png")
                        expected.save(artifacts / f"expected-{name}.png")
                    raise
                compare_or_update(name, sidebar, golden_dir, args.update, artifacts)

            if not expected_environment:
                (golden_dir).mkdir(parents=True, exist_ok=True)
                env_path.write_text(json.dumps({"environment": environment, "capture": CAPTURE_PARAMETERS, "metrics": metrics_by_geometry}, indent=2) + "\n")
                manifest["golden_update"] = str(golden_dir)
            manifest["result"] = "CAPTURED" if args.update else "PASS"
            if args.update:
                print(f"CAPTURED: candidate goldens written for separate review. Artifacts: {artifacts}")
            else:
                print(f"PASS: two stable idle sidebar captures match stored goldens. Artifacts: {artifacts}")
        except Exception as error:
            manifest["error"] = str(error)
            manifest["result"] = "FAIL" if isinstance(error, ImageMismatch) else "BLOCKED"
            if xterm is not None and xterm.poll() is None and window is not None:
                last_frame = artifacts / "failure-last-frame.png"
                try:
                    run(["scrot", "-o", "-w", window, str(last_frame)], child_env, timeout=5)
                    manifest["last_frame_png"] = str(last_frame)
                except CaptureError as capture_error:
                    manifest["last_frame_error"] = str(capture_error)
            raise
        finally:
            if xterm is not None:
                stop_process(xterm)
            if xvfb is not None:
                stop_process(xvfb)
            if xvfb_log is not None:
                xvfb_log.close()
            manifest.setdefault("result", "FAILED")
            manifest_path = artifacts / "manifest.json"
            manifest_path.write_text(json.dumps(manifest, indent=2) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, help="absolute path to the candidate Go CLI binary")
    parser.add_argument("--artifacts", required=True, help="directory for full screenshots and diagnostics")
    parser.add_argument("--golden-dir", help="override the reviewed fixture directory (for isolated mismatch tests)")
    parser.add_argument("--update", action="store_true", help="explicitly create/update idle PNG goldens and environment metadata")
    args = parser.parse_args()
    try:
        run_capture(args)
    except ImageMismatch as error:
        print(f"FAIL: {error}", file=sys.stderr)
        return 1
    except (CaptureError, OSError, json.JSONDecodeError) as error:
        try:
            artifacts = pathlib.Path(args.artifacts).resolve()
            artifacts.mkdir(parents=True, exist_ok=True)
            path = artifacts / "manifest.json"
            if not path.exists():
                path.write_text(json.dumps({"result": "BLOCKED", "error": str(error)}, indent=2) + "\n")
        except OSError:
            pass
        print(f"BLOCKED: {error}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
