package web

import (
	"errors"
	"fmt"
	"strings"

	"rsc.io/qr"
)

// RenderTerminalQR encodes content as a compact UTF-8 half-block QR code
// (using qr.L error correction and a 1-module quiet zone) suitable for
// scanning directly from a terminal window.
func RenderTerminalQR(content string) (string, error) {
	if strings.TrimSpace(content) == "" {
		return "", errors.New("cannot render QR code for empty content")
	}
	code, err := qr.Encode(content, qr.L)
	if err != nil {
		return "", fmt.Errorf("encode QR code: %w", err)
	}

	isLight := func(x, y int) bool {
		if x < 0 || y < 0 || x >= code.Size || y >= code.Size {
			return true // 1-module light quiet zone
		}
		return !code.Black(x, y)
	}

	var b strings.Builder
	for y := -1; y <= code.Size; y += 2 {
		for x := -1; x <= code.Size; x++ {
			top := isLight(x, y)
			bot := isLight(x, y+1)
			switch {
			case top && bot:
				b.WriteRune('█')
			case top && !bot:
				b.WriteRune('▀')
			case !top && bot:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}
