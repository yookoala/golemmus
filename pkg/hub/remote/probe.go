package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/yookoala/golemmus/pkg/wire"
)

// RemoteProbe captures environment, binary, and config facts from a remote host.
type RemoteProbe struct {
	OS                string
	Arch              string
	GoArch            string
	BinDir            string
	BinaryPath        string
	BinaryExists      bool
	InstalledVersion  string
	InstalledCommit   string
	InstalledProtocol int
	InstalledSHA256   string
	LegacyBinary      bool
	GoVersion         string
	ConfigPath        string
	ConfigExists      bool
	ExecutorPath      string
	ExecutorExists    bool
	ExecutorVersion   string
	ExecutorSHA256    string
	ClientPath        string
	ClientExists      bool
	ClientVersion     string
	ClientSHA256      string
}

// CompatStatus classifies the remote golemmus-hub binary against the local client.
type CompatStatus string

const (
	CompatMissing      CompatStatus = "missing"
	CompatIncompatible CompatStatus = "incompatible"
	CompatOutdated     CompatStatus = "outdated"
	CompatUpToDate     CompatStatus = "up_to_date"
)

// remoteProbeScript is intentionally a single-line POSIX script (no literal
// newlines) so it can be safely passed through any remote login shell,
// including csh/tcsh, via `sh -lc '...'`.
const remoteProbeScript = `sha256_of() { if [ -r "$1" ]; then if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" 2>/dev/null | { read -r h _ && printf '%s' "$h"; }; elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" 2>/dev/null | { read -r h _ && printf '%s' "$h"; }; fi; fi; }; OS=$(uname -s | tr '[:upper:]' '[:lower:]'); ARCH=$(uname -m); BIN_DIR="${XDG_USER_BIN:-$HOME/.local/bin}"; BIN_PATH="$BIN_DIR/golemmus-hub"; BIN_EXISTS=0; FOUND_BIN=""; if [ -x "$BIN_PATH" ]; then BIN_EXISTS=1; FOUND_BIN="$BIN_PATH"; elif FOUND_PATH=$(command -v golemmus-hub 2>/dev/null); then BIN_EXISTS=1; FOUND_BIN="$FOUND_PATH"; fi; VER_JSON=""; VER_PLAIN=""; HUB_SHA256=""; if [ "$BIN_EXISTS" = "1" ]; then VER_JSON=$("$FOUND_BIN" version --json 2>/dev/null || true); if [ -z "$VER_JSON" ]; then VER_PLAIN=$("$FOUND_BIN" version 2>/dev/null || true); fi; HUB_SHA256=$(sha256_of "$FOUND_BIN"); fi; EXEC_PATH="$BIN_DIR/golemmus-executor"; EXEC_EXISTS=0; FOUND_EXEC=""; if [ -x "$EXEC_PATH" ]; then EXEC_EXISTS=1; FOUND_EXEC="$EXEC_PATH"; elif FOUND_EP=$(command -v golemmus-executor 2>/dev/null); then EXEC_EXISTS=1; FOUND_EXEC="$FOUND_EP"; else CASE_ARCH="$ARCH"; case "$ARCH" in x86_64) CASE_ARCH=amd64;; aarch64) CASE_ARCH=arm64;; esac; CACHE_EXEC="${XDG_DATA_HOME:-$HOME/.local/share}/golemmus/bin/golemmus-executor-linux-$CASE_ARCH"; if [ -x "$CACHE_EXEC" ]; then EXEC_EXISTS=1; FOUND_EXEC="$CACHE_EXEC"; fi; fi; EXEC_VER=""; EXEC_SHA256=""; if [ "$EXEC_EXISTS" = "1" ]; then EXEC_VER=$("$FOUND_EXEC" version 2>/dev/null || true); EXEC_SHA256=$(sha256_of "$FOUND_EXEC"); fi; CLIENT_PATH="$BIN_DIR/golemmus"; CLIENT_EXISTS=0; FOUND_CLIENT=""; if [ -x "$CLIENT_PATH" ]; then CLIENT_EXISTS=1; FOUND_CLIENT="$CLIENT_PATH"; elif FOUND_CP=$(command -v golemmus 2>/dev/null); then CLIENT_EXISTS=1; FOUND_CLIENT="$FOUND_CP"; fi; CLIENT_VER=""; CLIENT_SHA256=""; if [ "$CLIENT_EXISTS" = "1" ]; then CLIENT_VER=$("$FOUND_CLIENT" version 2>/dev/null || true); CLIENT_SHA256=$(sha256_of "$FOUND_CLIENT"); fi; GO_VER=$(go version 2>/dev/null || true); CFG_PATH="${XDG_CONFIG_HOME:-$HOME/.config}/golemmus/config.yaml"; CFG_EXISTS=0; if [ -f "$CFG_PATH" ]; then CFG_EXISTS=1; fi; printf 'OS=%s\nARCH=%s\nBIN_DIR=%s\nBIN_PATH=%s\nBIN_EXISTS=%s\nVER_JSON=%s\nVER_PLAIN=%s\nHUB_SHA256=%s\nEXEC_PATH=%s\nEXEC_EXISTS=%s\nEXEC_VER=%s\nEXEC_SHA256=%s\nCLIENT_PATH=%s\nCLIENT_EXISTS=%s\nCLIENT_VER=%s\nCLIENT_SHA256=%s\nGO_VER=%s\nCFG_PATH=%s\nCFG_EXISTS=%s\n' "$OS" "$ARCH" "$BIN_DIR" "${FOUND_BIN:-$BIN_PATH}" "$BIN_EXISTS" "$VER_JSON" "$VER_PLAIN" "$HUB_SHA256" "${FOUND_EXEC:-$EXEC_PATH}" "$EXEC_EXISTS" "$EXEC_VER" "$EXEC_SHA256" "${FOUND_CLIENT:-$CLIENT_PATH}" "$CLIENT_EXISTS" "$CLIENT_VER" "$CLIENT_SHA256" "$GO_VER" "$CFG_PATH" "$CFG_EXISTS"`

// MapGoArch translates `uname -m` values to Go GOARCH names.
func MapGoArch(unameArch string) string {
	switch strings.ToLower(strings.TrimSpace(unameArch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "armv6l", "arm":
		return "arm"
	case "i386", "i686", "386":
		return "386"
	case "riscv64":
		return "riscv64"
	default:
		return strings.ToLower(strings.TrimSpace(unameArch))
	}
}

// ProbeRemote gathers remote OS, arch, install dir, golemmus-hub version/protocol,
// Go toolchain, and config existence in a single POSIX sh -lc call.
func ProbeRemote(ctx context.Context, runner SSHRunner, target Target) (*RemoteProbe, error) {
	res, err := runner.RunSSH(ctx, target, remoteProbeScript, nil)
	if err != nil {
		return nil, fmt.Errorf("probe remote %s: %w (stderr: %s)", target.Host, err, strings.TrimSpace(res.Stderr))
	}
	probe := &RemoteProbe{}
	var verJSON, verPlain string
	for _, line := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if !ok {
			continue
		}
		switch k {
		case "OS":
			probe.OS = strings.TrimSpace(v)
		case "ARCH":
			probe.Arch = strings.TrimSpace(v)
			probe.GoArch = MapGoArch(probe.Arch)
		case "BIN_DIR":
			probe.BinDir = strings.TrimSpace(v)
		case "BIN_PATH":
			probe.BinaryPath = strings.TrimSpace(v)
		case "BIN_EXISTS":
			probe.BinaryExists = strings.TrimSpace(v) == "1"
		case "VER_JSON":
			verJSON = strings.TrimSpace(v)
		case "VER_PLAIN":
			verPlain = strings.TrimSpace(v)
		case "GO_VER":
			probe.GoVersion = strings.TrimSpace(v)
		case "CFG_PATH":
			probe.ConfigPath = strings.TrimSpace(v)
		case "CFG_EXISTS":
			probe.ConfigExists = strings.TrimSpace(v) == "1"
		case "EXEC_PATH":
			probe.ExecutorPath = strings.TrimSpace(v)
		case "EXEC_EXISTS":
			probe.ExecutorExists = strings.TrimSpace(v) == "1"
		case "EXEC_VER":
			probe.ExecutorVersion = strings.TrimSpace(v)
		case "HUB_SHA256":
			probe.InstalledSHA256 = strings.ToLower(strings.TrimSpace(v))
		case "EXEC_SHA256":
			probe.ExecutorSHA256 = strings.ToLower(strings.TrimSpace(v))
		case "CLIENT_PATH":
			probe.ClientPath = strings.TrimSpace(v)
		case "CLIENT_EXISTS":
			probe.ClientExists = strings.TrimSpace(v) == "1"
		case "CLIENT_VER":
			probe.ClientVersion = strings.TrimSpace(v)
		case "CLIENT_SHA256":
			probe.ClientSHA256 = strings.ToLower(strings.TrimSpace(v))
		}
	}
	if probe.BinaryExists {
		if verJSON != "" {
			var parsed struct {
				Version  string `json:"version"`
				Commit   string `json:"commit"`
				Protocol int    `json:"protocol"`
			}
			if err := json.Unmarshal([]byte(verJSON), &parsed); err == nil && parsed.Protocol > 0 {
				probe.InstalledVersion = strings.TrimSpace(parsed.Version)
				probe.InstalledCommit = strings.TrimSpace(parsed.Commit)
				probe.InstalledProtocol = parsed.Protocol
			} else {
				probe.LegacyBinary = true
				probe.InstalledVersion = verPlain
			}
		} else {
			probe.LegacyBinary = true
			probe.InstalledVersion = verPlain
		}
	}
	return probe, nil
}

// CheckCompatibility classifies the remote binary status relative to the local
// client version, commit, and minimum supported hub protocol version.
func CheckCompatibility(probe *RemoteProbe, localVersion, localCommit string) (CompatStatus, string) {
	if probe == nil || !probe.BinaryExists {
		return CompatMissing, "golemmus-hub is not installed on the remote host"
	}
	if probe.LegacyBinary || probe.InstalledProtocol < wire.MinHubProtocolVersion {
		return CompatIncompatible, fmt.Sprintf("installed golemmus-hub (%s) does not support protocol v%d", nonEmpty(probe.InstalledVersion, "legacy"), wire.MinHubProtocolVersion)
	}
	localSem, localOK := parseSemver(localVersion)
	remoteSem, remoteOK := parseSemver(probe.InstalledVersion)
	if localOK && remoteOK {
		cmp := compareSemver(remoteSem, localSem)
		if cmp < 0 {
			return CompatOutdated, fmt.Sprintf("installed %s is older than local %s", probe.InstalledVersion, localVersion)
		}
		if cmp == 0 && localCommit != "" && probe.InstalledCommit != "" && probe.InstalledCommit != localCommit {
			return CompatOutdated, fmt.Sprintf("installed commit %s differs from local %s", probe.InstalledCommit, localCommit)
		}
		return CompatUpToDate, fmt.Sprintf("installed %s (protocol v%d) is up to date", probe.InstalledVersion, probe.InstalledProtocol)
	}
	if localCommit != "" && probe.InstalledCommit != "" && probe.InstalledCommit != localCommit {
		return CompatOutdated, fmt.Sprintf("installed commit %s differs from local %s", probe.InstalledCommit, localCommit)
	}
	return CompatUpToDate, fmt.Sprintf("installed %s (protocol v%d) is compatible", nonEmpty(probe.InstalledVersion, "dev"), probe.InstalledProtocol)
}

// CheckExecutorCompatibility classifies the remote golemmus-executor binary
// relative to the expected local version string (e.g. "v0.12.5 (abc1234)" or "v0.12.5").
func CheckExecutorCompatibility(probe *RemoteProbe, localVersion string) (CompatStatus, string) {
	if probe == nil || !probe.ExecutorExists {
		return CompatMissing, "golemmus-executor is not installed on the remote host"
	}
	remoteVer := strings.TrimSpace(probe.ExecutorVersion)
	wantVer := strings.TrimSpace(localVersion)
	if remoteVer == "" {
		return CompatOutdated, "installed golemmus-executor version could not be determined"
	}
	if wantVer != "" && remoteVer == wantVer {
		return CompatUpToDate, fmt.Sprintf("installed %s is up to date", remoteVer)
	}
	localSem, localOK := parseSemver(wantVer)
	remoteSem, remoteOK := parseSemver(remoteVer)
	localCommit := extractVersionCommit(wantVer)
	remoteCommit := extractVersionCommit(remoteVer)
	if localOK && remoteOK {
		cmp := compareSemver(remoteSem, localSem)
		if cmp < 0 {
			return CompatOutdated, fmt.Sprintf("installed %s is older than local %s", remoteVer, wantVer)
		}
		if cmp == 0 && localCommit != "" && remoteCommit != "" && remoteCommit != localCommit {
			return CompatOutdated, fmt.Sprintf("installed %s differs from local %s", remoteVer, wantVer)
		}
		return CompatUpToDate, fmt.Sprintf("installed %s is up to date", remoteVer)
	}
	if wantVer != "" && wantVer != "dev" && remoteVer != wantVer {
		return CompatOutdated, fmt.Sprintf("installed %s differs from local %s", remoteVer, wantVer)
	}
	return CompatUpToDate, fmt.Sprintf("installed %s is compatible", remoteVer)
}

// FileSHA256 computes the lowercase hex-encoded SHA-256 digest of the file at path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func shortSHA256(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// CheckCompatibilityWithSHA256 classifies the remote golemmus-hub binary using
// CheckCompatibility and additionally marks CompatUpToDate as CompatOutdated
// when both expectedSHA256 and probe.InstalledSHA256 are non-empty and differ.
func CheckCompatibilityWithSHA256(probe *RemoteProbe, localVersion, localCommit, expectedSHA256 string) (CompatStatus, string) {
	status, reason := CheckCompatibility(probe, localVersion, localCommit)
	if status == CompatUpToDate && probe != nil {
		want := strings.ToLower(strings.TrimSpace(expectedSHA256))
		got := strings.ToLower(strings.TrimSpace(probe.InstalledSHA256))
		if want != "" && got != "" && want != got {
			return CompatOutdated, fmt.Sprintf("installed binary checksum differs from local (remote %s != local %s)", shortSHA256(got), shortSHA256(want))
		}
	}
	return status, reason
}

// CheckExecutorCompatibilityWithSHA256 classifies the remote golemmus-executor
// binary using CheckExecutorCompatibility and additionally marks CompatUpToDate
// as CompatOutdated when both expectedSHA256 and probe.ExecutorSHA256 are
// non-empty and differ.
func CheckExecutorCompatibilityWithSHA256(probe *RemoteProbe, localVersion, expectedSHA256 string) (CompatStatus, string) {
	status, reason := CheckExecutorCompatibility(probe, localVersion)
	if status == CompatUpToDate && probe != nil {
		want := strings.ToLower(strings.TrimSpace(expectedSHA256))
		got := strings.ToLower(strings.TrimSpace(probe.ExecutorSHA256))
		if want != "" && got != "" && want != got {
			return CompatOutdated, fmt.Sprintf("installed binary checksum differs from local (remote %s != local %s)", shortSHA256(got), shortSHA256(want))
		}
	}
	return status, reason
}

// CheckClientCompatibility classifies the remote golemmus client binary
// relative to the expected local version string (e.g. "v0.12.5 (abc1234)" or "v0.12.5").
func CheckClientCompatibility(probe *RemoteProbe, localVersion string) (CompatStatus, string) {
	if probe == nil || !probe.ClientExists {
		return CompatMissing, "golemmus is not installed on the remote host"
	}
	remoteVer := strings.TrimSpace(probe.ClientVersion)
	wantVer := strings.TrimSpace(localVersion)
	if remoteVer == "" {
		return CompatOutdated, "installed golemmus version could not be determined"
	}
	if wantVer != "" && remoteVer == wantVer {
		return CompatUpToDate, fmt.Sprintf("installed %s is up to date", remoteVer)
	}
	localSem, localOK := parseSemver(wantVer)
	remoteSem, remoteOK := parseSemver(remoteVer)
	localCommit := extractVersionCommit(wantVer)
	remoteCommit := extractVersionCommit(remoteVer)
	if localOK && remoteOK {
		cmp := compareSemver(remoteSem, localSem)
		if cmp < 0 {
			return CompatOutdated, fmt.Sprintf("installed %s is older than local %s", remoteVer, wantVer)
		}
		if cmp == 0 && localCommit != "" && remoteCommit != "" && remoteCommit != localCommit {
			return CompatOutdated, fmt.Sprintf("installed %s differs from local %s", remoteVer, wantVer)
		}
		return CompatUpToDate, fmt.Sprintf("installed %s is up to date", remoteVer)
	}
	if wantVer != "" && wantVer != "dev" && remoteVer != wantVer {
		return CompatOutdated, fmt.Sprintf("installed %s differs from local %s", remoteVer, wantVer)
	}
	return CompatUpToDate, fmt.Sprintf("installed %s is compatible", remoteVer)
}

// CheckClientCompatibilityWithSHA256 classifies the remote golemmus client
// binary using CheckClientCompatibility and additionally marks CompatUpToDate
// as CompatOutdated when both expectedSHA256 and probe.ClientSHA256 are
// non-empty and differ.
func CheckClientCompatibilityWithSHA256(probe *RemoteProbe, localVersion, expectedSHA256 string) (CompatStatus, string) {
	status, reason := CheckClientCompatibility(probe, localVersion)
	if status == CompatUpToDate && probe != nil {
		want := strings.ToLower(strings.TrimSpace(expectedSHA256))
		got := strings.ToLower(strings.TrimSpace(probe.ClientSHA256))
		if want != "" && got != "" && want != got {
			return CompatOutdated, fmt.Sprintf("installed binary checksum differs from local (remote %s != local %s)", shortSHA256(got), shortSHA256(want))
		}
	}
	return status, reason
}

func extractVersionCommit(raw string) string {
	start := strings.LastIndexByte(raw, '(')
	end := strings.LastIndexByte(raw, ')')
	if start >= 0 && end > start+1 {
		return strings.TrimSpace(raw[start+1 : end])
	}
	return ""
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

type semver struct {
	major, minor, patch int
}

func parseSemver(raw string) (semver, bool) {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexAny(s, " (-"); idx > 0 {
		s = s[:idx]
	}
	s = strings.TrimPrefix(s, "v")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return semver{}, false
	}
	return semver{major: maj, minor: min, patch: pat}, true
}

func compareSemver(a, b semver) int {
	switch {
	case a.major != b.major:
		if a.major < b.major {
			return -1
		}
		return 1
	case a.minor != b.minor:
		if a.minor < b.minor {
			return -1
		}
		return 1
	case a.patch != b.patch:
		if a.patch < b.patch {
			return -1
		}
		return 1
	default:
		return 0
	}
}
