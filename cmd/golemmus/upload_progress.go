package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/yookoala/golemmus/pkg/hub/remote"
)

const defaultCLIProgressBarWidth = 24

func writerIsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// cliUploadProgressRenderer formats remote.UploadProgress events for CLI
// commands (`golemmus hub update` and the pre-TUI update prompt).
// In TTY mode it updates a single line in place using \r\x1b[K; in non-TTY
// mode it prints clean milestone lines without control sequences.
type cliUploadProgressRenderer struct {
	mu            sync.Mutex
	out           io.Writer
	isTTY         bool
	barWidth      int
	lineOpen      bool
	lastMilestone map[string]int
}

func newCLIUploadProgressRenderer(out io.Writer) *cliUploadProgressRenderer {
	return newCLIUploadProgressRendererWithTTY(out, writerIsTerminal(out))
}

func newCLIUploadProgressRendererWithTTY(out io.Writer, isTTY bool) *cliUploadProgressRenderer {
	return &cliUploadProgressRenderer{
		out:           out,
		isTTY:         isTTY,
		barWidth:      defaultCLIProgressBarWidth,
		lastMilestone: make(map[string]int),
	}
}

// Handle renders a single upload progress update.
func (r *cliUploadProgressRenderer) Handle(p remote.UploadProgress) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.out == nil {
		return
	}
	pct := uploadPercent(p)
	if r.isTTY {
		r.renderTTY(p, pct)
		return
	}
	r.renderNonTTY(p, pct)
}

// Finish terminates any open carriage-return line so subsequent output (such
// as an error message after an interrupted upload) starts on a fresh line.
func (r *cliUploadProgressRenderer) Finish() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.out == nil {
		return
	}
	if r.isTTY && r.lineOpen {
		fmt.Fprintln(r.out)
		r.lineOpen = false
	}
}

func (r *cliUploadProgressRenderer) renderTTY(p remote.UploadProgress, pct float64) {
	width := r.barWidth
	if width <= 0 {
		width = defaultCLIProgressBarWidth
	}
	filled := int(math.Round(pct / 100.0 * float64(width)))
	if filled < 0 {
		filled = 0
	}
	if filled > width {
		filled = width
	}
	bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
	sizes := formatUploadSizePair(p.Sent, p.Total)

	switch {
	case p.Done:
		rate := formatByteRate(p.Sent, p.Elapsed)
		if rate != "" {
			fmt.Fprintf(r.out, "\r\x1b[K  %-17s  [%s] %5.1f%%  %s  %s  done\n", p.Binary, bar, pct, sizes, rate)
		} else {
			fmt.Fprintf(r.out, "\r\x1b[K  %-17s  [%s] %5.1f%%  %s  done\n", p.Binary, bar, pct, sizes)
		}
		r.lineOpen = false
	case p.Verifying:
		fmt.Fprintf(r.out, "\r\x1b[K  %-17s  [%s] %5.1f%%  %s  verifying...", p.Binary, bar, pct, sizes)
		r.lineOpen = true
	default:
		rate := formatByteRate(p.Sent, p.Elapsed)
		if rate != "" {
			fmt.Fprintf(r.out, "\r\x1b[K  %-17s  [%s] %5.1f%%  %s  %s", p.Binary, bar, pct, sizes, rate)
		} else {
			fmt.Fprintf(r.out, "\r\x1b[K  %-17s  [%s] %5.1f%%  %s", p.Binary, bar, pct, sizes)
		}
		r.lineOpen = true
	}
}

func (r *cliUploadProgressRenderer) renderNonTTY(p remote.UploadProgress, pct float64) {
	if p.Done {
		rate := formatByteRate(p.Sent, p.Elapsed)
		if rate != "" {
			fmt.Fprintf(r.out, "    %s: 100%% (%s, %s) done\n", p.Binary, formatByteCount(p.Total), rate)
		} else {
			fmt.Fprintf(r.out, "    %s: 100%% (%s) done\n", p.Binary, formatByteCount(p.Total))
		}
		delete(r.lastMilestone, p.Binary)
		return
	}
	if p.Verifying {
		return
	}
	prev := r.lastMilestone[p.Binary]
	milestone := 0
	for _, m := range []int{25, 50, 75} {
		if pct >= float64(m) && m > prev {
			milestone = m
		}
	}
	if milestone == 0 {
		return
	}
	r.lastMilestone[p.Binary] = milestone
	rate := formatByteRate(p.Sent, p.Elapsed)
	if rate != "" {
		fmt.Fprintf(r.out, "    %s: %d%% (%s, %s)\n", p.Binary, milestone, formatUploadSizePair(p.Sent, p.Total), rate)
	} else {
		fmt.Fprintf(r.out, "    %s: %d%% (%s)\n", p.Binary, milestone, formatUploadSizePair(p.Sent, p.Total))
	}
}

func uploadPercent(p remote.UploadProgress) float64 {
	if p.Total <= 0 {
		if p.Done || p.Verifying {
			return 100.0
		}
		return 0.0
	}
	pct := float64(p.Sent) * 100.0 / float64(p.Total)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func formatByteCount(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n < kib:
		return fmt.Sprintf("%d B", n)
	case n < mib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	case n < gib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	default:
		return fmt.Sprintf("%.2f GiB", float64(n)/gib)
	}
}

func formatUploadSizePair(sent, total int64) string {
	if sent < 0 {
		sent = 0
	}
	if total <= 0 {
		return formatByteCount(sent)
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case total < kib:
		return fmt.Sprintf("%d / %d B", sent, total)
	case total < mib:
		return fmt.Sprintf("%.1f / %.1f KiB", float64(sent)/kib, float64(total)/kib)
	case total < gib:
		return fmt.Sprintf("%.1f / %.1f MiB", float64(sent)/mib, float64(total)/mib)
	default:
		return fmt.Sprintf("%.2f / %.2f GiB", float64(sent)/gib, float64(total)/gib)
	}
}

func formatByteRate(bytes int64, elapsed time.Duration) string {
	if bytes <= 0 || elapsed <= 0 {
		return ""
	}
	bps := float64(bytes) / elapsed.Seconds()
	const (
		kib = 1024.0
		mib = 1024.0 * kib
		gib = 1024.0 * mib
	)
	switch {
	case bps < kib:
		return fmt.Sprintf("%.0f B/s", bps)
	case bps < mib:
		return fmt.Sprintf("%.1f KiB/s", bps/kib)
	case bps < gib:
		return fmt.Sprintf("%.1f MiB/s", bps/mib)
	default:
		return fmt.Sprintf("%.2f GiB/s", bps/gib)
	}
}
