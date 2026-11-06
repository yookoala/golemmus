# Visual regression checks

`test-sidebar-visual.py` captures the running terminal UI and compares real
framebuffer pixels with checked-in PNG fixtures. It is an opt-in visual test,
not part of `go test ./...`. It needs a graphical stack, but creates its own
private Xvfb display; no desktop session, visible display, keypresses, or
provider credentials are required.

Run all commands below from the `golemmus/` repository root. The helper
requires absolute paths for executable binaries; absolute artifact paths are
shown below to make scratch output locations explicit.

## Prerequisites

- Go version supported by `go.mod` (`go 1.26.3`), to build the application
  and input fixture.
- Python 3 with Pillow (`PIL`) installed. Pillow is the only third-party
  Python package required; this change introduces no additional project
  dependencies.
- For the default **sidebar** suite: `Xvfb`, `xterm`, `xdotool`, `scrot`,
  `fc-match` (fontconfig), the DejaVu Sans Mono font, and `infocmp` with the
  `xterm-direct` terminfo entry.
- For **input** scope: `Xvfb`, Kitty **0.47.1**, `xdotool`, `scrot`,
  `fc-match`, DejaVu Sans Mono, `stty`, and Mesa's software renderer
  (`llvmpipe`). Input tests use Kitty rather than xterm because xterm's
  font-rasterized half-row seam differs by a pixel; Kitty is the recorded
  pixel backend for this exact input contract.

On Fedora, install the prerequisites as root. The `xterm` package also
provides the `xterm-direct` terminfo entry, and `fontconfig`/`ncurses` supply
`fc-match`/`infocmp`:

```sh
dnf install -y xorg-x11-server-Xvfb xterm scrot xdotool dejavu-sans-mono-fonts \
  fontconfig ncurses python3 python3-pillow
```

Input scope additionally requires the exact Kitty version recorded by the
fixture metadata plus Mesa's software renderer:

```sh
dnf install -y kitty mesa-dri-drivers
```

Package names and availability vary by OS and release. A distribution `kitty`
package that resolves to a version other than the pinned one blocks the input
suite; check `kitty --version` before running it.

Each suite compares the current tool, font, and capture environment with its
`environment.json`. Matching executable names alone is not sufficient: tool
versions, font resolution, and other recorded details must match. A mismatch
blocks the run rather than silently accepting different pixels. Check the
relevant metadata before changing tools or regenerating fixtures.

## Build and quick checks

Create scratch space and build both executables to absolute paths:

```sh
mkdir -p /tmp/opencode/sidebar-visual
go build -o /tmp/opencode/sidebar-visual/golemmus ./cmd/golemmus
go build -o /tmp/opencode/sidebar-visual/input-fixture ./scripts/testdata/input-visual/fixture
```

Run the normal Go suite and the six focused pixel-contract tests separately:

```sh
go test ./...
python3 scripts/testdata/input-visual/test_helper.py
```

The focused helper tests need Python and Pillow, but no X server or terminal
emulator. They cover exact input/gutter pixels and detection of colored SGR
sequences when `NO_COLOR` is set.

## Run the visual checks

The default scope is `sidebar`: two xterm/Xvfb captures at 162×38 and 100×40
PTY cells, compared to the approved sidebar PNGs. The simulated TUI stream
uses deterministic content and does not contact an AI provider.

```sh
env -u DISPLAY python3 scripts/test-sidebar-visual.py \
  --binary /tmp/opencode/sidebar-visual/golemmus \
  --artifacts /tmp/opencode/sidebar-visual/sidebar-run
```

Input scope uses Kitty/Xvfb and additionally requires the test-only fixture
binary. It exercises the real CLI and production `BasicStateModel` through a
PTY, including streaming/ready states, resize, multiline input, settings,
sidebar visibility, `NO_COLOR`, and ordinary and Unicode fixture content.
The fixture does not need application configuration or credentials.

```sh
env -u DISPLAY python3 scripts/test-sidebar-visual.py \
  --scope input \
  --binary /tmp/opencode/sidebar-visual/golemmus \
  --fixture-binary /tmp/opencode/sidebar-visual/input-fixture \
  --artifacts /tmp/opencode/sidebar-visual/input-run \
  --handoff-dir /tmp/opencode/sidebar-visual/input-handoff
```

The explicit handoff directory above keeps evidence out of the checkout. If
omitted, input scope writes selected screenshots and a manifest to the
**parent workspace** `temp/input-visual/` directory, creating it if needed.
The script may replace same-named handoff files there; use a scratch override
for routine runs.

`--timeout` (default 45 seconds) controls bounded state/capture waits in input
scope only; sidebar scope uses its fixed internal waits. Keep separate
`--artifacts` directories for separate runs so diagnostics are not confused.

## Results and artifacts

Exit status is meaningful for automation:

- `0`: comparison passed, or explicit golden update completed. Input scope may
  also return 0 with `CANDIDATE_MATCH`; that is explicitly **not acceptance**.
- `1`: captured pixels do not match the expected pixels (`FAIL`).
- `2`: capture or setup was blocked (for example a missing tool, environment
  mismatch, or timeout). Check the error and manifest; this is not a pass.

During capture, the helper writes `manifest.json` under `--artifacts` when
possible; early dependency/argument errors or an unwritable path may produce
only stderr. Sidebar artifacts include full-window/sidebar PNGs, logs,
metrics, and a best-effort failure frame. Input artifacts include full Kitty
screenshots, grid/input crops, comparisons, logs, and metrics. Raw data is
under `/tmp/opencode/input-visual/` or `/tmp/opencode/sidebar-visual/`; these
are scratch paths separate from the handoff directory.

**Known intermittent capture issue:** input scope may miss `Streaming` and
block with exit 2 despite `Ready`. A reviewed Unicode run timed out after 370
samples (0 `Streaming`, 369 `Ready`) but passed on retry with fresh
artifact/handoff dirs. Retain logs/manifest and retry with fresh
`--artifacts` and `--handoff-dir`; do not update/approve to silence it.
Investigate recurrences; this alone does not establish an application
correctness failure.

Default expected images and environment metadata are stored in:

- `scripts/testdata/sidebar-visual/` for the xterm sidebar checks.
- `scripts/testdata/input-visual/` for the Kitty input/gutter checks.

## Updating visual fixtures safely

Do not use `--update` to make an unexpected difference disappear. First
capture candidate images into a scratch golden directory (the directory must
be separate from the checked-in fixtures):

```sh
mkdir -p /tmp/opencode/sidebar-visual/sidebar-candidate
env -u DISPLAY python3 scripts/test-sidebar-visual.py \
  --binary /tmp/opencode/sidebar-visual/golemmus \
  --artifacts /tmp/opencode/sidebar-visual/sidebar-update \
  --golden-dir /tmp/opencode/sidebar-visual/sidebar-candidate \
  --update
```

Input candidates use the same explicit process with `--scope input`,
`--fixture-binary`, and a separate `--golden-dir`; keep `--handoff-dir` in
scratch too. An update writes candidate PNGs and environment metadata. Input
metadata is marked `CANDIDATE_ONLY`, and the command's `CANDIDATE` result is
not approval.

Inspect the candidate PNGs directly and independently against the intended
pixel contract before copying reviewed files into a fixture directory. For
input fixtures, preserve the reviewed PNG SHA-256 values in
`environment.json` (`reviewed_golden_sha256`) and set `review_status` to
`APPROVED` only after that independent image inspection. Do not approve a
candidate solely because the capture command or pixel comparison succeeds.
Then run the normal comparison without `--update` against the approved
fixtures.

`--allow-candidate-goldens` is only for local repeatability checks against
existing unapproved input candidates. A match reports `CANDIDATE_MATCH` and
never substitutes for independent review or acceptance.

## CLI options

Run `python3 scripts/test-sidebar-visual.py --help` for the authoritative
usage. Options are:

- `--binary` and `--artifacts` (required): absolute candidate executable and
  output directory.
- `--scope sidebar|input` (default `sidebar`): select the xterm sidebar or
  Kitty input suite.
- `--fixture-binary`: absolute test fixture executable; required for input.
- `--golden-dir`: override the relevant expected-image and metadata directory.
- `--handoff-dir`: override input evidence handoff location.
- `--timeout`: positive input-scope state/capture wait, in seconds.
- `--allow-candidate-goldens`: compare pending input candidates for local
  repeatability only; it cannot be combined with `--update`.
- `--update`: explicitly write/update PNGs and environment metadata as
  candidates; review them independently before acceptance.
