package tui

import (
	"os"

	"github.com/charmbracelet/x/ansi"
)

// Everything that moves is drawn from the run's frame counter (one frame per
// 100 ms, see spinTick), so nothing moves, and nothing is redrawn, while goh
// is idle. The words never change with the frame: only a mark or a color
// does, so a screen without colors or a copied line reads the same.

var (
	pulseFrames = []string{"●", "●", "●", "●", "○", "○", "○", "○"}
	taskFrames  = []string{"◐", "◓", "◑", "◒"}
)

func spinner(frame int) string { return spinFrames[frame%len(spinFrames)] }

// shimmer draws text in fg with a short bright band travelling along it.
func shimmer(text string, width int, fg, bg string, frame int) string {
	w := min(textWidth(text), width)
	if os.Getenv("NO_COLOR") != "" || w < 1 {
		return cell(text, width, fg, bg)
	}
	const band, rest = 6, 24 // cells lit, and cells of pause between two passes
	plain := ansi.Strip(cell(text, width, "", ""))
	from := (frame*2)%(w+band+rest) - band
	to := min(w, from+band)
	from = max(0, from)
	if from >= to {
		return paint(plain, fg, bg)
	}
	return paint(ansi.Cut(plain, 0, from), fg, bg) +
		paint(ansi.Cut(plain, from, to), foreground, bg) +
		paint(ansi.Cut(plain, to, width), fg, bg)
}
