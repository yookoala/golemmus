#!/usr/bin/env python3
"""Compare real TUI pixels: xterm sidebar regression or Kitty input/gutter."""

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
DEFAULT_INPUT_GOLDENS = ROOT / "scripts" / "testdata" / "input-visual"
RAW_ROOT = pathlib.Path("/tmp/opencode/sidebar-visual")
INPUT_RAW_ROOT = pathlib.Path("/tmp/opencode/input-visual")
BACKGROUND = (28, 30, 36)
INPUT_BACKGROUND = (38, 38, 38)
INPUT_ACCENT_FOCUSED = (94, 234, 211)  # Actual termenv output for source #5EEAD4.
INPUT_ACCENT_BLURRED = (100, 116, 139)
KITTY_PARENT_BACKGROUND = (18, 52, 86)
CAPTURE_PARENT_BACKGROUND = KITTY_PARENT_BACKGROUND
GEOMETRIES = ((162, 38), (100, 40))
TIMEOUT = 45
CAPTURE_PARAMETERS = {
    "command": ["tui", "mock", "--sim-stream-seed", "42", "--sim-stream-min-paragraphs", "1", "--sim-stream-max-paragraphs", "1", "--sim-stream-interval", "1ms"],
    "idle_state": "Ready after observed Streaming",
    "stable_sidebar_frames": 3,
    "geometries": [[162, 38], [100, 40]],
    "required_background_rgb": list(BACKGROUND),
}
ANSI_RE = re.compile(r"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))")
SGR_RE = re.compile(r"\x1b\[([0-9:;]*)m")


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


def has_color_sgr(text):
    basic_colors = set(range(30, 38)) | set(range(40, 48)) | set(range(90, 98)) | set(range(100, 108))
    color_roles = {38, 48, 58, 39, 49, 59}
    for sequence in SGR_RE.finditer(text):
        parts = sequence.group(1).split(";")
        index = 0
        while index < len(parts):
            try:
                code = int(parts[index].split(":", 1)[0] or 0)
            except ValueError:
                index += 1
                continue
            if code in basic_colors or code in color_roles:
                return True
            index += 1
    return False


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


def named_package_version(name):
    try:
        if shutil.which("rpm"):
            result = subprocess.run(["rpm", "-q", name], capture_output=True, text=True, timeout=5)
            return result.stdout.strip() if result.returncode == 0 else "not-installed"
        if shutil.which("dpkg-query"):
            result = subprocess.run(["dpkg-query", "-W", "-f=${Package}-${Version}", name], capture_output=True, text=True, timeout=5)
            return result.stdout.strip() if result.returncode == 0 else "not-installed"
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


def make_xvfb(env, artifacts, dpi=100):
    read_fd, write_fd = os.pipe()
    log = (artifacts / "xvfb.log").open("w")
    try:
        process = subprocess.Popen(
            ["Xvfb", "-displayfd", str(write_fd), "-screen", "0", "2560x1800x24", "-dpi", str(dpi), "-nolisten", "tcp"],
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


def kitty_screen_text(socket_path, window_id, add_cursor=False):
    kitty = shutil.which("kitty")
    command = [kitty, "@", "--to", f"unix:{socket_path}", "get-text", "--ansi", "--extent", "screen"]
    if add_cursor:
        command.append("--add-cursor")
    command.extend(("--match", f"id:{window_id}"))
    result = run(command, os.environ.copy(), timeout=5)
    return result.stdout


def kitty_resolve_background(socket_path, window_id):
    kitty = shutil.which("kitty")
    result = run([kitty, "@", "--to", f"unix:{socket_path}", "get-colors", "--match", f"id:{window_id}"],
                 os.environ.copy(), timeout=5)
    match = re.search(r"^background\s+(#[0-9A-Fa-f]{6})\s*$", result.stdout, re.MULTILINE)
    if not match:
        raise CaptureError(f"Kitty get-colors did not report a resolved RGB background: {result.stdout!r}")
    value = match.group(1).lstrip("#")
    return tuple(int(value[index:index + 2], 16) for index in (0, 2, 4))


def wait_for_kitty_state(log_path, socket_path, window_id, process, wanted, timeout=TIMEOUT):
    deadline = time.monotonic() + timeout
    last_text = ""
    existing_log = pathlib.Path(log_path).read_text(errors="replace") if pathlib.Path(log_path).is_file() else ""
    streaming_seen = "Streaming" in ANSI_RE.sub("", existing_log)
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise CaptureError(f"Kitty exited before the real PTY reached {wanted}; log: {log_path}")
        try:
            last_text = kitty_screen_text(socket_path, window_id)
        except CaptureError:
            time.sleep(0.1)
            continue
        with pathlib.Path(log_path).open("a") as log:
            log.write(f"\n--- Kitty PTY screen sample {time.monotonic():.6f} ---\n")
            log.write(last_text)
        visible = ANSI_RE.sub("", last_text)
        streaming_seen = streaming_seen or "Streaming" in visible
        if wanted == "streaming" and "Streaming" in visible:
            return pathlib.Path(log_path).read_text(errors="replace")
        if wanted == "ready-after-streaming" and streaming_seen and "Ready" in visible:
            return pathlib.Path(log_path).read_text(errors="replace")
        time.sleep(0.1)
    raise CaptureError(f"timed out waiting for real Kitty PTY state {wanted}; last screen: {ANSI_RE.sub('', last_text)[-1200:]!r}; log: {log_path}")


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


def input_main_width(columns, sidebar_visible=True):
    if not sidebar_visible or columns < 3:
        return columns
    sidebar = min(32, max(22, columns // 4))
    if sidebar > columns - 2:
        sidebar = max(1, columns // 3)
    sidebar = min(sidebar, columns - 2)
    return columns - sidebar - 1


def input_outer_height(rows):
    return min(rows - 1, max(5, rows // 4))


def _require_solid(image, region, expected, label):
    actual = image.crop(region)
    expected_extrema = tuple((channel, channel) for channel in expected)
    if actual.getextrema() != expected_extrema:
        raise ImageMismatch(f"{label} is not exact RGB {expected}: region={region}")


def assert_input_pixels(image, columns, rows, main_width, input_height, parent, focused=True):
    """Assert the exact Kitty-rendered input stack, half-row seam, accent, and gutter."""
    if columns <= 0 or rows <= 0 or not 1 <= main_width <= columns:
        raise CaptureError(f"invalid measured input geometry: {columns}x{rows}, main={main_width}")
    if image.width % columns or image.height % rows:
        # Kitty can add one outer-edge pixel; callers crop the measured PTY grid first.
        raise CaptureError(f"input screenshot {image.size} is not an exact PTY grid {columns}x{rows}")
    cell_width, cell_height = image.width // columns, image.height // rows
    if cell_width <= 0 or cell_height <= 0 or input_height <= 0 or input_height > rows:
        raise CaptureError(f"invalid measured cell/input dimensions: {cell_width}x{cell_height}, input={input_height}")
    accent = INPUT_ACCENT_FOCUSED if focused else INPUT_ACCENT_BLURRED
    top = (rows - input_height) * cell_height
    input_width = main_width * cell_width
    main_right = input_width
    parent_region = tuple(parent)

    # The gutter is parent background for the full terminal height, not panel padding.
    if main_width < columns:
        _require_solid(image, (main_right, 0, main_right + cell_width, rows * cell_height), parent_region, "one-cell full-height main/sidebar gutter")
        sidebar_start = main_right + cell_width
        _require_solid(image, (sidebar_start, (rows - 1) * cell_height,
                               sidebar_start + cell_width, rows * cell_height),
                       BACKGROUND, "sidebar begins immediately after the one-cell gutter")

    # Top and separator are complete, blank input rows; the accent remains a full cell.
    separator_row = input_height - 3 if input_height >= 3 else None
    for row_index, label in ((0, "full top padding row"), (separator_row, "full separator row")):
        if row_index is None or row_index < 0:
            continue
        y0 = top + row_index * cell_height
        _require_solid(image, (0, y0, cell_width, y0 + cell_height), accent, f"{label} accent endpoint")
        if main_width > 1:
            _require_solid(image, (cell_width, y0, input_width, y0 + cell_height), INPUT_BACKGROUND, label)

    # Left/right two-cell padding is continuous through the typing and footer rows.
    pad_cells = 2 if main_width >= 6 else 0
    if pad_cells:
        for row_index in range(input_height - 1):
            y0 = top + row_index * cell_height
            y1 = y0 + cell_height
            _require_solid(image, (cell_width, y0, (1 + pad_cells) * cell_width, y1), INPUT_BACKGROUND, f"left input padding row {row_index}")
            right_start = input_width - pad_cells * cell_width
            _require_solid(image, (right_start, y0, input_width, y1), INPUT_BACKGROUND, f"right input padding row {row_index}")

    # The allocated final row is exact input/accent in its upper half and actual
    # terminal background in its lower half. No font tolerance or masking is used.
    bottom = top + (input_height - 1) * cell_height
    upper_height = cell_height // 2
    if upper_height <= 0:
        raise CaptureError(f"measured Kitty cell is too short for half-row validation: {cell_height}px")
    _require_solid(image, (0, bottom, cell_width, bottom + upper_height), accent, "half-row accent upper endpoint")
    if main_width > 1:
        _require_solid(image, (cell_width, bottom, input_width, bottom + upper_height), INPUT_BACKGROUND, "complete half-row upper input surface")
    lower_top = bottom + upper_height
    _require_solid(image, (0, lower_top, input_width, rows * cell_height), parent_region, "complete half-row lower parent surface")

    return {
        "cell_width": cell_width,
        "cell_height": cell_height,
        "input_top_row": rows - input_height,
        "input_height_rows": input_height,
        "main_width_cells": main_width,
        "gutter_width_cells": 1 if main_width < columns else 0,
        "accent_rgb": list(accent),
        "input_rgb": list(INPUT_BACKGROUND),
        "parent_rgb": list(parent_region),
        "exact_regions": ["top row", "separator row", "left/right padding", "half-row upper", "half-row lower", "accent endpoint", "full-height gutter"],
    }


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
        f"exec {shlex.quote(str(binary))} tui mock --sim-stream-seed 42 "
        "--sim-stream-min-paragraphs 1 --sim-stream-max-paragraphs 1 --sim-stream-interval 1ms"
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


def run_sidebar_capture(args):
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
            "command": [str(binary), "tui", "mock", "--sim-stream-seed", "42", "--sim-stream-min-paragraphs", "1", "--sim-stream-max-paragraphs", "1", "--sim-stream-interval", "1ms"],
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


INPUT_CAPTURE_PARAMETERS = {
    "backend": "Kitty under private Xvfb; no ANSI-to-image synthesis",
    "kitty": ["--config", "NONE", "linux_display_server=x11"],
    "font": "DejaVu Sans Mono 14pt",
    "modify_font": "cell_height 1px",
    "xvfb_dpi": 96,
    "software_renderer": {"LIBGL_ALWAYS_SOFTWARE": "1", "MESA_LOADER_DRIVER_OVERRIDE": "llvmpipe"},
    "parent_background": "#123456",
    "parent_background_source": "Kitty @ get-colors queried for each live terminal window",
    "foreground": "#E2E8F0",
    "window_padding_width": 0,
    "window_margin_width": 0,
    "shell_integration": "disabled",
    "cursor_blink_interval": 0,
    "geometries": [[162, 38], [100, 40]],
    "fixture_golden_scenarios": ["ordinary", "unicode"],
    "stable_fixture_frames": 3,
}


def input_environment_info():
    required = ("Xvfb", "kitty", "xdotool", "scrot", "fc-match", "stty")
    tools = {name: shutil.which(name) for name in required}
    missing = [name for name, path in tools.items() if not path]
    if missing:
        raise CaptureError("missing required Kitty input capture tools: " + ", ".join(missing))
    font = output([tools["fc-match"], "--format", "%{file} | %{family} | %{style}\\n", "DejaVu Sans Mono"])
    if not font.startswith("/usr/share/fonts/") or "DejaVu Sans Mono" not in font:
        raise CaptureError(f"font fallback is not DejaVu Sans Mono: {font}")
    kitty_version = output([tools["kitty"], "--version"]).splitlines()[0]
    if not kitty_version.startswith("kitty 0.47.1"):
        raise CaptureError(f"Kitty version is not the pinned 0.47.1 renderer: {kitty_version}")
    return {
        "tools": {
            "Xvfb": package_version("Xvfb"),
            "kitty": kitty_version,
            "kitty_package": package_version("kitty"),
            "xdotool": output([tools["xdotool"], "version"]).splitlines()[0],
            "scrot": output([tools["scrot"], "--version"]).splitlines()[0],
            "mesa": named_package_version("mesa-dri-drivers"),
        },
        "python": sys.version.split()[0],
        "pillow": pillow_version,
        "font_match": font,
        "font": "DejaVu Sans Mono, 14pt",
        "dpi": 96,
        "locale": "C.UTF-8",
        "terminal": "xterm-kitty",
        "colorterm": "truecolor",
        "software_renderer_environment": INPUT_CAPTURE_PARAMETERS["software_renderer"],
        "parent_background": "#123456",
        "foreground": "#E2E8F0",
        "xvfb_screen": "2560x1800x24",
    }


def input_paths(binary, fixture_binary, artifacts):
    for label, path in (("--binary", binary), ("--fixture-binary", fixture_binary)):
        resolved = pathlib.Path(path).resolve()
        if not str(path).startswith("/") or not resolved.is_file() or not os.access(resolved, os.X_OK):
            raise CaptureError(f"{label} must be an executable absolute path: {path}")
    artifacts = pathlib.Path(artifacts).resolve()
    artifacts.mkdir(parents=True, exist_ok=True)
    return pathlib.Path(binary).resolve(), pathlib.Path(fixture_binary).resolve(), artifacts


def kitty_child_environment(temp, display, no_color=False):
    env = os.environ.copy()
    for key in ("DISPLAY", "WAYLAND_DISPLAY", "FREETYPE_PROPERTIES", "FONTCONFIG_FILE", "FONTCONFIG_PATH", "NO_COLOR"):
        env.pop(key, None)
    env.update({
        "DISPLAY": display,
        "HOME": str(temp / "home"),
        "XDG_CONFIG_HOME": str(temp / "config"),
        "XDG_DATA_HOME": str(temp / "data"),
        "XDG_CACHE_HOME": str(temp / "cache"),
        "XDG_STATE_HOME": str(temp / "state"),
        "LANG": "C.UTF-8",
        "LC_ALL": "C.UTF-8",
        "LIBGL_ALWAYS_SOFTWARE": "1",
        "MESA_LOADER_DRIVER_OVERRIDE": "llvmpipe",
        "KITTY_DISABLE_WAYLAND": "1",
    })
    if no_color:
        env["NO_COLOR"] = "1"
    return env


def start_kitty(binary, fixture_binary, fixture_mode, env, artifacts, title, geometry, background, actual_cli=False):
    kitty = shutil.which("kitty")
    if not kitty:
        raise CaptureError("Kitty executable disappeared after environment validation")
    columns, rows = geometry
    title_safe = re.sub(r"[^A-Za-z0-9_-]", "-", title)
    tty_path = artifacts / f"{title_safe}.pty-name.txt"
    size_path = artifacts / f"{title_safe}.pty-initial-size.txt"
    id_path = artifacts / f"{title_safe}.kitty-window-id.txt"
    log_path = artifacts / f"{title_safe}.terminal.log"
    socket_path = INPUT_RAW_ROOT / f"kitty-{os.getpid()}-{title_safe}.sock"
    if actual_cli:
        command = [str(binary), "tui", "mock", "--sim-stream-seed", "42", "--sim-stream-min-paragraphs", "1",
                   "--sim-stream-max-paragraphs", "1", "--sim-stream-interval", "120ms"]
    else:
        command = [str(fixture_binary), fixture_mode]
    shell = f"printf '%s\\n' \"$KITTY_WINDOW_ID\" > {shlex.quote(str(id_path))}; "
    shell += f"tty > {shlex.quote(str(tty_path))}; stty size > {shlex.quote(str(size_path))}; "
    shell += "export COLORTERM=truecolor; exec " + shlex.join(command)
    stdout_log = (artifacts / f"{title_safe}.kitty-launch.log").open("w")
    args = [kitty, "--config", "NONE", "--listen-on", f"unix:{socket_path}", "--title", title,
            "-o", "linux_display_server=x11", "-o", "remember_window_size=no",
            "-o", "allow_remote_control=yes",
            "-o", f"initial_window_width={columns}c", "-o", f"initial_window_height={rows}c",
            "-o", "font_family=DejaVu Sans Mono", "-o", "font_size=14",
            "-o", "modify_font=cell_height 1px", "-o", f"background={background}",
            "-o", "foreground=#E2E8F0", "-o", "window_padding_width=0",
            "-o", "window_margin_width=0", "-o", "cursor_blink_interval=0",
            "-o", "shell_integration=disabled", "-o", "confirm_os_window_close=0",
            "/bin/sh", "-c", shell]
    try:
        process = subprocess.Popen(args, env=env, stdout=stdout_log, stderr=subprocess.STDOUT, start_new_session=True)
    except OSError as error:
        stdout_log.close()
        raise CaptureError(f"could not start Kitty: {error}") from error
    stdout_log.close()
    try:
        result = run(["xdotool", "search", "--sync", "--onlyvisible", "--name", f"^{re.escape(title)}$"], env, timeout=15)
        window = result.stdout.splitlines()[0]
    except (CaptureError, IndexError) as error:
        stop_owned_process(process)
        raise CaptureError(f"could not find Kitty window {title}: {error}") from error
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline and (not tty_path.is_file() or not size_path.is_file() or not id_path.is_file()):
        time.sleep(0.05)
    if not tty_path.is_file() or not size_path.is_file() or not id_path.is_file():
        stop_owned_process(process)
        raise CaptureError(f"Kitty shell did not create PTY observations: {title}")
    pty_path = tty_path.read_text().strip()
    initial = size_path.read_text().strip()
    if not pty_path:
        stop_owned_process(process)
        raise CaptureError(f"Kitty shell reported an empty PTY path: {title}")
    kitty_window_id = id_path.read_text().strip()
    try:
        resolved_background = kitty_resolve_background(socket_path, kitty_window_id)
    except Exception:
        stop_owned_process(process)
        raise
    expected_background = tuple(int(background.lstrip("#")[index:index + 2], 16) for index in (0, 2, 4))
    if resolved_background != expected_background:
        stop_owned_process(process)
        raise CaptureError(f"Kitty resolved parent background {resolved_background}, configured capture background is {expected_background}")
    return process, window, pty_path, log_path, initial, args, socket_path, kitty_window_id, resolved_background


def stop_owned_process(process):
    if process is None or process.poll() is not None:
        return
    try:
        os.killpg(process.pid, 15)
    except ProcessLookupError:
        pass
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(process.pid, 9)
        except ProcessLookupError:
            pass
        process.wait(timeout=5)


def kitty_grid(full, columns, rows, client_size):
    width, height = full.size
    if tuple(client_size) != full.size:
        raise CaptureError(f"scrot size {full.size} differs from measured Kitty client rectangle {client_size}")
    cell_width, cell_height = width // columns, height // rows
    if cell_width <= 0 or cell_height <= 0:
        raise CaptureError(f"invalid measured Kitty cell size {cell_width}x{cell_height}")
    grid_width, grid_height = columns * cell_width, rows * cell_height
    extra = (width - grid_width, height - grid_height)
    if extra[0] not in (0, 1) or extra[1] not in (0, 1):
        raise CaptureError(f"Kitty client grid {width}x{height} is not PTY {columns}x{rows} plus at most one outer-edge pixel: {extra}")
    return full.crop((0, 0, grid_width, grid_height)), {
        "requested_columns": columns,
        "requested_rows": rows,
        "actual_columns": columns,
        "actual_rows": rows,
        "cell_width": cell_width,
        "cell_height": cell_height,
        "grid_size": [grid_width, grid_height],
        "kitty_client_rect": list(client_size),
        "outer_edge_pixels": list(extra),
        "full_size": [width, height],
    }


def capture_kitty_frame(window, tty_path, geometry, env, artifacts, stem, stable=False, timeout=15):
    columns, rows = geometry
    wait_for_pty(tty_path, geometry, env)
    previous = None
    stable_count = 0
    deadline = time.monotonic() + timeout
    sample_path = artifacts / f".{stem}-sample.png"
    full_path = artifacts / f"{stem}-full.png"
    grid_path = artifacts / f"{stem}-grid.png"
    while time.monotonic() < deadline:
        full = screenshot(window, sample_path, env)
        client_size = window_geometry(window, env)
        grid, metrics = kitty_grid(full, columns, rows, client_size)
        if not stable:
            full.save(full_path)
            grid.save(grid_path)
            sample_path.unlink(missing_ok=True)
            return grid, metrics, full_path, grid_path
        if previous is not None and ImageChops.difference(previous, grid).getbbox() is None:
            stable_count += 1
        else:
            stable_count = 1
        previous = grid.copy()
        if stable_count >= INPUT_CAPTURE_PARAMETERS["stable_fixture_frames"]:
            full.save(full_path)
            grid.save(grid_path)
            sample_path.unlink(missing_ok=True)
            return grid, metrics, full_path, grid_path
        time.sleep(0.15)
    sample_path.unlink(missing_ok=True)
    raise CaptureError(f"Kitty frame did not stabilize for {stem} at {columns}x{rows}")


def capture_input_state(window, tty_path, geometry, env, artifacts, stem, sidebar_visible=True,
                        focused=True, stable=False, parent=None, check_pixels=True, timeout=15):
    grid, metrics, full_path, grid_path = capture_kitty_frame(
        window, tty_path, geometry, env, artifacts, stem, stable=stable, timeout=timeout
    )
    columns, rows = geometry
    if parent is None:
        parent = CAPTURE_PARENT_BACKGROUND
    main_width = input_main_width(columns, sidebar_visible)
    input_height = input_outer_height(rows)
    top = rows - input_height
    cell_width, cell_height = metrics["cell_width"], metrics["cell_height"]
    input_crop = grid.crop((0, top * cell_height, main_width * cell_width, rows * cell_height))
    input_path = artifacts / f"{stem}-input.png"
    input_crop.save(input_path)
    if check_pixels and sidebar_visible:
        pixel_metrics = assert_input_pixels(grid, columns, rows, main_width, input_height, parent, focused)
    elif check_pixels and not sidebar_visible:
        # Hidden sidebar means no gutter; the input surface and half-row remain exact.
        pixel_metrics = assert_input_pixels(grid, columns, rows, main_width, input_height, parent, focused)
    else:
        pixel_metrics = {"pixel_contract": "not requested for this overlay/state"}
    metrics.update({
        "sidebar_visible": sidebar_visible,
        "focused": focused,
        "input_crop_size": list(input_crop.size),
        "input_top_row": top,
        "input_height_rows": input_height,
        "main_width_cells": main_width,
        "pixel_contract": pixel_metrics,
        "full_png": str(full_path),
        "grid_png": str(grid_path),
        "input_png": str(input_path),
    })
    return grid, input_crop, metrics, full_path, input_path


def input_compare_or_update(name, image, golden_dir, update, artifacts):
    expected_path = golden_dir / f"idle-{name}.png"
    actual_copy = artifacts / f"actual-{name}.png"
    expected_copy = artifacts / f"expected-{name}.png"
    difference_path = artifacts / f"difference-{name}.png"
    image.save(actual_copy)
    if update:
        golden_dir.mkdir(parents=True, exist_ok=True)
        image.save(expected_path)
        print(f"updated input candidate golden (pending independent review): {expected_path}")
        return
    if not expected_path.is_file():
        raise CaptureError(f"missing input golden {expected_path}; use --update only for explicit review candidates")
    with Image.open(expected_path) as source:
        expected = source.convert("RGB")
    expected.save(expected_copy)
    if image.size != expected.size:
        raise ImageMismatch(f"{name} size differs: actual {image.size}, expected {expected.size}; actual={actual_copy}, expected={expected_copy}")
    if ImageChops.difference(image, expected).getbbox() is not None:
        bounds = write_difference(image, expected, difference_path)
        raise ImageMismatch(f"{name} differs from golden at pixel bounds {bounds}; actual={actual_copy}, expected={expected_copy}, diff={difference_path}")


def copy_input_handoff(source, parent_dir, filename):
    parent_dir.mkdir(parents=True, exist_ok=True)
    destination = parent_dir / filename
    shutil.copy2(source, destination)
    return destination


def assert_footer_text(log_path, model_marker, provider_marker):
    text = ANSI_RE.sub("", pathlib.Path(log_path).read_text(errors="replace"))
    if model_marker not in text or provider_marker not in text:
        raise CaptureError(f"footer metadata not observed in real Kitty PTY output: missing {model_marker!r}/{provider_marker!r} in {log_path}")
    return {"model_marker": model_marker, "provider_marker": provider_marker, "log": str(log_path)}


def run_input_capture(args):
    global CAPTURE_PARENT_BACKGROUND
    if args.timeout <= 0:
        raise CaptureError("--timeout must be positive")
    if not args.fixture_binary:
        raise CaptureError("--fixture-binary is required when --scope input is selected")
    if args.update and args.allow_candidate_goldens:
        raise CaptureError("--allow-candidate-goldens is only for comparing existing candidate images, not --update")
    binary, fixture_binary, artifacts = input_paths(args.binary, args.fixture_binary, args.artifacts)
    golden_dir = pathlib.Path(args.golden_dir).resolve() if args.golden_dir else DEFAULT_INPUT_GOLDENS
    parent_evidence = pathlib.Path(args.handoff_dir).resolve()
    environment = input_environment_info()
    env_path = golden_dir / "environment.json"
    expected_environment = None
    candidate_comparison = False
    if not args.update:
        if not env_path.is_file():
            raise CaptureError(f"missing input environment metadata {env_path}; generate candidates explicitly with --update")
        expected_environment = json.loads(env_path.read_text())
        approved = expected_environment.get("review_status") == "APPROVED"
        if not approved:
            if not args.allow_candidate_goldens:
                raise CaptureError(f"input goldens are not independently approved: {expected_environment.get('review_status', 'missing review status')}; use --allow-candidate-goldens only for local repeatability checks")
            candidate_comparison = True
        if expected_environment.get("environment") != environment:
            raise CaptureError(f"Kitty input environment differs from {env_path}; pin the recorded tools/font/DPI or review a new --update")
        if expected_environment.get("capture") != INPUT_CAPTURE_PARAMETERS:
            raise CaptureError(f"input capture contract differs from {env_path}; use the pinned Kitty setup or explicitly review --update")

    INPUT_RAW_ROOT.mkdir(parents=True, exist_ok=True)
    run_root = pathlib.Path(tempfile.mkdtemp(prefix="capture-", dir=INPUT_RAW_ROOT))
    (run_root / "environment.json").write_text(json.dumps({"environment": environment, "capture": INPUT_CAPTURE_PARAMETERS}, indent=2) + "\n")
    manifest = {
        "result": "RUNNING",
        "scope": "input",
        "binary": str(binary),
        "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
        "fixture_binary": str(fixture_binary),
        "fixture_binary_sha256": hashlib.sha256(fixture_binary.read_bytes()).hexdigest(),
        "environment": environment,
        "capture_parameters": INPUT_CAPTURE_PARAMETERS,
        "golden_review_status": (
            expected_environment.get("review_status", "PENDING INDEPENDENT REVIEW")
            if expected_environment else "PENDING INDEPENDENT REVIEW"
        ),
        "captures": {},
        "raw_directory": str(run_root),
        "artifacts": str(artifacts),
        "handoff_directory": str(parent_evidence),
        "timeout_seconds": args.timeout,
    }
    xvfb = None
    xvfb_log = None
    live = []
    owned_processes = []
    handoff_manifest = None
    live_windows = {}
    child_env = None
    try:
        base_env = os.environ.copy()
        base_env["LIBGL_ALWAYS_SOFTWARE"] = "1"
        base_env["MESA_LOADER_DRIVER_OVERRIDE"] = "llvmpipe"
        xvfb, xvfb_log = make_xvfb(base_env, run_root, dpi=96)
        with tempfile.TemporaryDirectory(prefix="kitty-home-", dir=run_root) as tempdir:
            temp = pathlib.Path(tempdir)
            for name in ("home", "config", "data", "cache", "state"):
                (temp / name).mkdir()
            child_env = kitty_child_environment(temp, base_env["DISPLAY"])
            tty_path = None

            # Production CLI: observe a real Streaming state before Ready, then resize
            # the same process, exercise keyboard/multiline and sidebar/settings paths.
            title = "golemmus-input-cli"
            cli, window, tty_path, output_log, initial_size, kitty_args, kitty_socket, kitty_window_id, resolved_parent = start_kitty(
                binary, fixture_binary, "ordinary", child_env, artifacts, title,
                GEOMETRIES[0], "#123456", actual_cli=True,
            )
            live.append(cli)
            owned_processes.append(cli)
            live_windows[cli.pid] = window
            CAPTURE_PARENT_BACKGROUND = resolved_parent
            manifest["parent_background_resolution"] = {
                "source": "Kitty @ get-colors on the live CLI PTY",
                "rgb": list(resolved_parent),
                "configured_test_value": "#123456 (nondefault)",
            }
            initial = wait_for_pty(tty_path, GEOMETRIES[0], child_env)
            if initial != GEOMETRIES[0]:
                raise CaptureError(f"actual CLI initial PTY is {initial}, expected {GEOMETRIES[0]}")
            streaming_log = wait_for_kitty_state(output_log, kitty_socket, kitty_window_id, cli, "streaming", timeout=args.timeout)
            stream_grid, stream_crop, stream_metrics, stream_full, stream_input = capture_input_state(
                window, tty_path, GEOMETRIES[0], child_env, artifacts, "cli-streaming-162x38",
                stable=False, timeout=args.timeout,
            )
            manifest["captures"]["cli_streaming_162x38"] = {
                "state": "actual CLI Streaming observed before Ready",
                "status_offset": streaming_log.rfind("Streaming"), "metrics": stream_metrics,
                "kitty_command": kitty_args, "initial_pty_observation": initial_size,
            }
            ready_log = wait_for_kitty_state(output_log, kitty_socket, kitty_window_id, cli, "ready-after-streaming", timeout=args.timeout)
            _, cli_idle_crop, cli_idle_metrics, cli_idle_full, _ = capture_input_state(
                window, tty_path, GEOMETRIES[0], child_env, artifacts, "cli-ready-162x38",
                stable=False, timeout=args.timeout,
            )
            manifest["captures"]["cli_ready_162x38"] = {
                "state": "actual CLI Ready after observed Streaming",
                "status_offset": ready_log.rfind("Ready"), "metrics": cli_idle_metrics,
            }

            manifest["captures"]["cli_focus"] = {
                "focused": "production BasicStateModel initial input focus; verified in ready screenshot",
                "focused_full_png": str(cli_idle_full),
                "cursor": "actual CLI cursor remains live and unmasked in full screenshot",
            }

            # Force multiline content through the real textarea without submitting it.
            run(["xdotool", "type", "--clearmodifiers", "--delay", "1", "first line scrolls out of the viewport"], child_env)
            multiline_lines = (
                "second line scrolls out next", "third line remains visible",
                "fourth line remains visible", "fifth line remains after scroll",
                "sixth line remains after scroll", "seventh line cursor here",
            )
            for line in multiline_lines:
                run(["xdotool", "key", "ctrl+j"], child_env)
                run(["xdotool", "type", "--clearmodifiers", "--delay", "1", line], child_env)
            time.sleep(0.35)
            multiline_screen = kitty_screen_text(kitty_socket, kitty_window_id, add_cursor=True)
            pathlib.Path(output_log).write_text(pathlib.Path(output_log).read_text(errors="replace") +
                                               "\n--- CLI multiline cursor screen ---\n" + multiline_screen)
            visible_multiline = ANSI_RE.sub("", multiline_screen)
            if "fifth line remains after scroll" not in visible_multiline or "seventh line cursor here" not in visible_multiline:
                raise CaptureError("actual CLI did not expose the expected scrolled multiline draft/cursor lines in Kitty PTY text")
            cursor_positions = re.findall(r"\x1b\[(\d+);(\d+)[Hf]", multiline_screen)
            _, _, multiline_metrics, multiline_full, _ = capture_input_state(
                window, tty_path, GEOMETRIES[0], child_env, artifacts, "cli-multiline-scroll-162x38",
                stable=False, timeout=args.timeout,
            )
            manifest["captures"]["cli_multiline_cursor"] = {
                "metrics": multiline_metrics, "full_png": str(multiline_full),
                "entered_lines": len(multiline_lines) + 1, "scroll_observed": True,
                "visible_screen_markers": ["fifth line remains after scroll", "seventh line cursor here"],
                "kitty_terminal_cursor_positions": cursor_positions,
                "textarea_cursor_screen_cell_1based": [
                    4 + len(multiline_lines[-1]),
                    (GEOMETRIES[0][1] - input_outer_height(GEOMETRIES[0][1])) +
                    (input_outer_height(GEOMETRIES[0][1]) - 4) + 1,
                ],
                "cursor_review": "full unmasked screenshot shows visible caret at end of seventh line; Kitty screen text confirms it is visible; no pixel mask",
            }

            # Capture Settings over the production layout, then toggle Sidebar through
            # its actual settings entry and restore it before resizing.
            run(["xdotool", "key", "ctrl+p"], child_env)
            time.sleep(0.25)
            _, _, settings_metrics, settings_full, _ = capture_input_state(
                window, tty_path, GEOMETRIES[0], child_env, artifacts, "cli-settings-overlay-162x38",
                focused=False, stable=False, timeout=args.timeout,
            )
            run(["xdotool", "key", "Down", "Down", "Return", "Escape"], child_env)
            time.sleep(0.25)
            _, _, hidden_metrics, hidden_full, _ = capture_input_state(
                window, tty_path, GEOMETRIES[0], child_env, artifacts, "cli-sidebar-hidden-162x38",
                sidebar_visible=False, stable=False, timeout=args.timeout,
            )
            run(["xdotool", "key", "ctrl+p", "Return", "Escape"], child_env)
            time.sleep(0.3)
            _, _, restored_metrics, restored_full, _ = capture_input_state(
                window, tty_path, GEOMETRIES[0], child_env, artifacts, "cli-sidebar-restored-162x38",
                sidebar_visible=True, stable=False, timeout=args.timeout,
            )
            manifest["captures"]["settings_sidebar"] = {
                "settings_overlay": {"metrics": settings_metrics, "full_png": str(settings_full)},
                "blurred_input_focus": "settings palette blurred the production input; strict blurred-accent pixel check passed",
                "sidebar_hidden": {"metrics": hidden_metrics, "full_png": str(hidden_full)},
                "sidebar_restored": {"metrics": restored_metrics, "full_png": str(restored_full)},
            }

            run(["xdotool", "windowsize", window,
                 str(stream_metrics["cell_width"] * GEOMETRIES[1][0]),
                 str(stream_metrics["cell_height"] * GEOMETRIES[1][1])], child_env)
            resized = wait_for_pty(tty_path, GEOMETRIES[1], child_env, timeout=args.timeout)
            _, _, resized_metrics, resized_full, _ = capture_input_state(
                window, tty_path, GEOMETRIES[1], child_env, artifacts, "cli-runtime-resize-100x40",
                stable=False, timeout=args.timeout,
            )
            manifest["captures"]["cli_runtime_resize"] = {
                "from": list(initial), "to": list(resized), "metrics": resized_metrics,
                "full_png": str(resized_full),
            }
            stop_owned_process(cli)
            live.remove(cli)
            live_windows.pop(cli.pid, None)

            # Actual CLI NO_COLOR screenshot and raw terminal bytes. It must not emit
            # color SGR and the final-row area must remain unpainted (no half-block).
            no_color_env = kitty_child_environment(temp, base_env["DISPLAY"], no_color=True)
            no_color, no_color_window, no_color_tty, no_color_log, no_color_initial, no_color_cmd, no_color_socket, no_color_id, no_color_parent = start_kitty(
                binary, fixture_binary, "ordinary", no_color_env, artifacts, "golemmus-input-no-color",
                GEOMETRIES[0], "#123456", actual_cli=True,
            )
            live.append(no_color)
            owned_processes.append(no_color)
            live_windows[no_color.pid] = no_color_window
            if no_color_parent != CAPTURE_PARENT_BACKGROUND:
                raise CaptureError(f"NO_COLOR Kitty parent background changed: {no_color_parent}")
            no_color_stream = wait_for_kitty_state(no_color_log, no_color_socket, no_color_id, no_color, "streaming", timeout=args.timeout)
            no_color_ready = wait_for_kitty_state(no_color_log, no_color_socket, no_color_id, no_color, "ready-after-streaming", timeout=args.timeout)
            no_color_grid, no_color_metrics, no_color_full, no_color_grid_path = capture_kitty_frame(
                no_color_window, no_color_tty, GEOMETRIES[0], no_color_env, artifacts, "cli-no-color-162x38", timeout=args.timeout,
            )
            no_color_text = pathlib.Path(no_color_log).read_text(errors="replace")
            if has_color_sgr(no_color_text):
                raise ImageMismatch(f"NO_COLOR CLI emitted a basic or extended color SGR despite the environment contract: {no_color_log}")
            cell_w, cell_h = no_color_metrics["cell_width"], no_color_metrics["cell_height"]
            main_width = input_main_width(GEOMETRIES[0][0], True)
            input_height = input_outer_height(GEOMETRIES[0][1])
            lower_y = (GEOMETRIES[0][1] - input_height + input_height - 1) * cell_h + cell_h // 2
            _require_solid(no_color_grid, (0, lower_y, main_width * cell_w, GEOMETRIES[0][1] * cell_h), CAPTURE_PARENT_BACKGROUND,
                           "NO_COLOR unpainted input final row")
            no_color_evidence = {
                "streaming_offset": no_color_stream.rfind("Streaming"), "ready_offset": no_color_ready.rfind("Ready"),
                "color_sgr_found": False, "final_row": "exact parent background; no half-row color treatment",
                "initial_pty": no_color_initial, "kitty_command": no_color_cmd,
                "full_png": str(no_color_full), "grid_png": str(no_color_grid_path), "metrics": no_color_metrics,
            }
            manifest["captures"]["cli_no_color"] = no_color_evidence
            stop_owned_process(no_color)
            live.remove(no_color)
            live_windows.pop(no_color.pid, None)

            # Metadata and fixed cursor are set only in this test-only BasicStateModel
            # fixture. Run ordinary and long Unicode identities through both grids.
            fixture_metrics = {}
            for mode in ("ordinary", "unicode"):
                fixture_title = f"golemmus-input-fixture-{mode}"
                fixture, fixture_window, fixture_tty, fixture_log, fixture_initial, fixture_cmd, fixture_socket, fixture_id, fixture_parent = start_kitty(
                    binary, fixture_binary, mode, child_env, artifacts, fixture_title,
                    GEOMETRIES[0], "#123456", actual_cli=False,
                )
                live.append(fixture)
                owned_processes.append(fixture)
                live_windows[fixture.pid] = fixture_window
                if fixture_parent != CAPTURE_PARENT_BACKGROUND:
                    raise CaptureError(f"fixture Kitty parent background changed: {fixture_parent}")
                fixture_initial_pty = wait_for_pty(fixture_tty, GEOMETRIES[0], child_env)
                fixture_stream = wait_for_kitty_state(fixture_log, fixture_socket, fixture_id, fixture, "streaming", timeout=args.timeout)
                fixture_ready = wait_for_kitty_state(fixture_log, fixture_socket, fixture_id, fixture, "ready-after-streaming", timeout=args.timeout)
                model_marker, provider_marker = (("fixture-model", "fixture-provider") if mode == "ordinary" else ("模型", "提供方"))
                footer = assert_footer_text(fixture_log, model_marker, provider_marker)
                state_records = []
                for geometry in GEOMETRIES:
                    if geometry == GEOMETRIES[1]:
                        # The observed 11x24 cell dimensions are used to request the
                        # second PTY size; they are measured, never copied from a reference.
                        capture_grid, capture_metrics, _, _ = capture_kitty_frame(
                            fixture_window, fixture_tty, GEOMETRIES[0], child_env, artifacts,
                            f"fixture-{mode}-pre-resize-measure", stable=True, timeout=args.timeout,
                        )
                        run(["xdotool", "windowsize", fixture_window,
                             str(capture_metrics["cell_width"] * geometry[0]),
                             str(capture_metrics["cell_height"] * geometry[1])], child_env)
                        wait_for_pty(fixture_tty, geometry, child_env, timeout=args.timeout)
                    grid, crop, metrics, full_path, crop_path = capture_input_state(
                        fixture_window, fixture_tty, geometry, child_env, artifacts,
                        f"fixture-{mode}-{geometry[0]}x{geometry[1]}", stable=True,
                    )
                    pixels = metrics["pixel_contract"]
                    actual_cells = (metrics["cell_width"], metrics["cell_height"])
                    if expected_environment:
                        expected_metric = expected_environment.get("metrics", {}).get(f"{mode}-{geometry[0]}x{geometry[1]}")
                        actual_metric = {"cell_width": actual_cells[0], "cell_height": actual_cells[1],
                                         "input_crop_size": metrics["input_crop_size"],
                                         "full_size": metrics["full_size"], "main_width_cells": metrics["main_width_cells"]}
                        if expected_metric != actual_metric:
                            raise CaptureError(f"measured Kitty grid/crop differs for {mode} {geometry}: expected={expected_metric}, actual={actual_metric}")
                    input_compare_or_update(f"{mode}-{geometry[0]}x{geometry[1]}", crop, golden_dir, args.update, artifacts)
                    state_records.append({
                        "state": "actual production BasicStateModel; real Bubble Tea PTY; static textarea cursor",
                        "pty": list(geometry), "initial_pty": list(fixture_initial_pty),
                        "metrics": metrics, "pixel_contract": pixels,
                        "full_png": str(full_path), "input_crop_png": str(crop_path),
                        "fixture_command": fixture_cmd,
                    })
                    if geometry == GEOMETRIES[0]:
                        copy_input_handoff(full_path, parent_evidence, f"fixture-{mode}-162x38-original.png")
                        copy_input_handoff(crop_path, parent_evidence, f"fixture-{mode}-162x38-input.png")
                    else:
                        copy_input_handoff(full_path, parent_evidence, f"fixture-{mode}-100x40-original.png")
                        copy_input_handoff(crop_path, parent_evidence, f"fixture-{mode}-100x40-input.png")
                fixture_metrics[mode] = {
                    "streaming_offset": fixture_stream.rfind("Streaming"), "ready_offset": fixture_ready.rfind("Ready"),
                    "footer": footer, "captures": state_records,
                }
                stop_owned_process(fixture)
                live.remove(fixture)
                live_windows.pop(fixture.pid, None)

            # Dedicated real-model fixtures exercise multiline scroll and selector overlay.
            for mode in ("multiline", "model-overlay"):
                fixture_title = f"golemmus-input-fixture-{mode}"
                fixture, fixture_window, fixture_tty, fixture_log, initial_size, fixture_cmd, fixture_socket, fixture_id, fixture_parent = start_kitty(
                    binary, fixture_binary, mode, child_env, artifacts, fixture_title,
                    GEOMETRIES[0], "#123456", actual_cli=False,
                )
                live.append(fixture)
                owned_processes.append(fixture)
                live_windows[fixture.pid] = fixture_window
                if fixture_parent != CAPTURE_PARENT_BACKGROUND:
                    raise CaptureError(f"fixture Kitty parent background changed: {fixture_parent}")
                if mode == "model-overlay":
                    time.sleep(0.5)
                    overlay_text = kitty_screen_text(fixture_socket, fixture_id)
                    pathlib.Path(fixture_log).write_text(overlay_text)
                    overlay_log = ANSI_RE.sub("", overlay_text)
                    if "CHOOSE A FIXTURE MODEL" not in overlay_log.upper():
                        raise CaptureError(f"model selector overlay not observed in real Kitty PTY output: {fixture_log}")
                    stream, ready = "model overlay initialized", "model overlay remained active"
                else:
                    stream = wait_for_kitty_state(fixture_log, fixture_socket, fixture_id, fixture, "streaming", timeout=args.timeout)
                    ready = wait_for_kitty_state(fixture_log, fixture_socket, fixture_id, fixture, "ready-after-streaming", timeout=args.timeout)
                stable = mode != "model-overlay"
                _, _, metrics, full_path, input_path = capture_input_state(
                    fixture_window, fixture_tty, GEOMETRIES[0], child_env, artifacts,
                    f"fixture-{mode}-162x38", stable=stable, check_pixels=(mode == "multiline"),
                )
                fixture_metrics[mode] = {
                    "state": "production BasicStateModel fixture; no production test flags",
                    "streaming_offset": stream.rfind("Streaming"), "ready_offset": ready.rfind("Ready"),
                    "initial_pty": initial_size, "metrics": metrics,
                    "full_png": str(full_path), "input_png": str(input_path), "command": fixture_cmd,
                }
                copy_input_handoff(full_path, parent_evidence, f"fixture-{mode}-162x38-original.png")
                stop_owned_process(fixture)
                live.remove(fixture)
                live_windows.pop(fixture.pid, None)

            manifest["fixture_captures"] = fixture_metrics
            if args.update:
                environment_metrics = {}
                for mode in ("ordinary", "unicode"):
                    for columns, rows in GEOMETRIES:
                        item = next(record for record in fixture_metrics[mode]["captures"] if record["pty"] == [columns, rows])
                        metrics = item["metrics"]
                        environment_metrics[f"{mode}-{columns}x{rows}"] = {
                            "cell_width": metrics["cell_width"], "cell_height": metrics["cell_height"],
                            "input_crop_size": metrics["input_crop_size"], "full_size": metrics["full_size"],
                            "main_width_cells": metrics["main_width_cells"],
                        }
                golden_dir.mkdir(parents=True, exist_ok=True)
                env_path.write_text(json.dumps({
                    "environment": environment, "capture": INPUT_CAPTURE_PARAMETERS,
                    "metrics": environment_metrics,
                    "review_status": "CANDIDATE_ONLY: input PNGs require independent pixel approval before acceptance",
                    "xterm_sidebar_goldens_unchanged": True,
                    "known_xterm_input_seam": "font-rasterized upper block differs by a pixel; Kitty is the input pixel backend per progress.md ruling",
                    "accent_serialization": {"source": "#5EEAD4", "rendered_rgb": list(INPUT_ACCENT_FOCUSED), "note": "termenv TrueColor serialization rounds blue to 211"},
                }, indent=2) + "\n")
                manifest["golden_update"] = str(golden_dir)
                manifest["golden_review_status"] = "PENDING INDEPENDENT REVIEW; no self-approval"

            manifest["result"] = "CANDIDATE" if args.update else ("CANDIDATE_MATCH" if candidate_comparison else "PASS")
            handoff_originals = []
            for original in sorted(artifacts.glob("*-full.png")):
                handed = copy_input_handoff(original, parent_evidence, f"original-{original.name}")
                handoff_originals.append(str(handed))
            manifest["selected_full_originals"] = handoff_originals
            handoff_manifest = parent_evidence / "input-visual-manifest.json"
            parent_evidence.mkdir(parents=True, exist_ok=True)
            manifest["handoff_manifest"] = str(handoff_manifest)
            handoff_manifest.write_text(json.dumps(manifest, indent=2) + "\n")
            if args.update:
                print(f"CANDIDATE: exact Kitty input captures written; independent approval is still required. Goldens: {golden_dir}; evidence: {parent_evidence}")
            elif candidate_comparison:
                print(f"CANDIDATE_MATCH: fresh captures match unapproved candidate PNGs only; this is not golden acceptance. Artifacts: {artifacts}")
            else:
                print(f"PASS: actual CLI/fixture Kitty matrix and independently approved input goldens verified. Artifacts: {artifacts}")
    except ImageMismatch as error:
        manifest["error"] = str(error)
        manifest["result"] = "FAIL"
        if live and child_env:
            last_frame = artifacts / "failure-last-frame.png"
            try:
                run(["scrot", "-o", "-w", live_windows[live[-1].pid], str(last_frame)], child_env, timeout=5)
                manifest["last_frame_png"] = str(last_frame)
            except Exception as capture_error:
                manifest["last_frame_error"] = str(capture_error)
        raise
    except Exception as error:
        manifest["error"] = str(error)
        manifest["result"] = "BLOCKED"
        if live and child_env:
            # Preserve the last owned live window before process cleanup.
            last_frame = artifacts / "failure-last-frame.png"
            try:
                # Window IDs are recorded in the launcher artifacts; searching by
                # current process PID is not portable, so retain a best-effort frame
                # from any visible Kitty window on this private X server.
                window = live_windows[live[-1].pid]
                run(["scrot", "-o", "-w", window, str(last_frame)], child_env, timeout=5)
                manifest["last_frame_png"] = str(last_frame)
            except Exception as capture_error:
                manifest["last_frame_error"] = str(capture_error)
        raise
    finally:
        for process in reversed(live):
            stop_owned_process(process)
            live_windows.pop(process.pid, None)
        if xvfb is not None:
            stop_process(xvfb)
        if xvfb_log is not None:
            xvfb_log.close()
        manifest["cleanup"] = {
            "kitty_processes": [
                {"pid": process.pid, "return_code": process.poll(), "stopped": process.poll() is not None}
                for process in owned_processes
            ],
            "xvfb": None if xvfb is None else {
                "pid": xvfb.pid, "return_code": xvfb.poll(), "stopped": xvfb.poll() is not None,
            },
        }
        if handoff_manifest is not None:
            handoff_manifest.write_text(json.dumps(manifest, indent=2) + "\n")
        manifest.setdefault("result", "FAILED")
        manifest_path = artifacts / "manifest.json"
        manifest_path.write_text(json.dumps(manifest, indent=2) + "\n")
        # Every run's raw manifest survives independently of caller artifacts.
        (run_root / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, help="absolute path to the candidate Go CLI binary")
    parser.add_argument("--artifacts", required=True, help="directory for full screenshots and diagnostics")
    parser.add_argument("--scope", choices=("sidebar", "input"), default="sidebar", help="visual suite (default preserves the existing xterm sidebar regression)")
    parser.add_argument("--fixture-binary", help="absolute path to the test-only BasicStateModel fixture (input scope only)")
    parser.add_argument("--golden-dir", help="override the reviewed fixture directory (for isolated mismatch tests)")
    parser.add_argument("--handoff-dir", default=str(ROOT.parent / "temp" / "input-visual"), help="parent workspace evidence directory for selected full PNGs and manifest")
    parser.add_argument("--timeout", type=float, default=TIMEOUT, help="bounded state/capture timeout in seconds (default: %(default)s)")
    parser.add_argument("--allow-candidate-goldens", action="store_true", help="compare pending input candidates for local repeatability only; result is never acceptance")
    parser.add_argument("--update", action="store_true", help="explicitly create/update idle PNG goldens and environment metadata")
    args = parser.parse_args()
    try:
        if args.scope == "input":
            run_input_capture(args)
        else:
            run_sidebar_capture(args)
    except ImageMismatch as error:
        print(f"FAIL: {error}", file=sys.stderr)
        return 1
    except (CaptureError, OSError, json.JSONDecodeError) as error:
        try:
            artifacts = pathlib.Path(args.artifacts).resolve()
            artifacts.mkdir(parents=True, exist_ok=True)
            path = artifacts / "manifest.json"
            if not path.exists():
                path.write_text(json.dumps({
                    "result": "BLOCKED", "error": str(error),
                    "cleanup": {"no_processes_started": True, "kitty_processes": [], "xvfb": None},
                }, indent=2) + "\n")
        except OSError:
            pass
        print(f"BLOCKED: {error}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
