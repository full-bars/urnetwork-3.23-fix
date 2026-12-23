package urnettools

import (
	"github.com/urnetwork/connect/internal/tui"
)

// Block-digit fonts for the Scoreboard big rate numerals.
// Tall (5 rows) is used on wide/tall cards; compact (3 rows) on 80-col cards.

var blendDigits5 = map[rune][5]string{
	'0': {"████", "█  █", "█  █", "█  █", "████"},
	'1': {"  ██", "   █", "   █", "   █", "   █"},
	'2': {"████", "   █", "████", "█   ", "████"},
	'3': {"████", "   █", "████", "   █", "████"},
	'4': {"█  █", "█  █", "████", "   █", "   █"},
	'5': {"████", "█   ", "████", "   █", "████"},
	'6': {"████", "█   ", "████", "█  █", "████"},
	'7': {"████", "   █", "   █", "   █", "   █"},
	'8': {"████", "█  █", "████", "█  █", "████"},
	'9': {"████", "█  █", "████", "   █", "████"},
	'.': {"  ", "  ", "  ", "  ", "██"},
	'-': {"    ", "    ", "████", "    ", "    "},
}

var blendDigits3 = map[rune][3]string{
	'0': {"███", "█ █", "███"},
	'1': {" ██", "  █", "  █"},
	'2': {"███", "▄██", "██▄"},
	'3': {"███", " ██", "███"},
	'4': {"█ █", "███", "  █"},
	'5': {"███", "██▄", "▄██"},
	'6': {"███", "█▄█", "███"},
	'7': {"███", "  █", "  █"},
	'8': {"███", "███", "███"},
	'9': {"███", "▀██", "███"},
	'.': {" ", " ", "█"},
	'-': {"   ", "███", "   "},
}

func bigNumberWidth(text string, tall bool) int {
	w := 0
	for i, r := range text {
		if i > 0 {
			w++
		}
		if tall {
			if g, ok := blendDigits5[r]; ok {
				w += tui.StringWidth(g[0])
			} else {
				w++
			}
		} else {
			if g, ok := blendDigits3[r]; ok {
				w += tui.StringWidth(g[0])
			} else {
				w++
			}
		}
	}
	return w
}

// drawBigNumber paints text as block digits at (x, y). On ASCII themes or when
// text cannot fit in the buffer, it falls back to a bold single-line figure.
func drawBigNumber(b *tui.Buffer, x, y int, text string, tall bool, style tui.Style, ascii bool) int {
	rows := 3
	if tall {
		rows = 5
	}
	if ascii || b.Height() < y+rows || bigNumberWidth(text, tall) > b.Width()-x {
		b.Put(tui.Truncate(text, max(b.Width()-x, 0), ascii), x, y, style)
		return 1
	}
	cx := x
	for i, r := range text {
		if i > 0 {
			cx++
		}
		if tall {
			if g, ok := blendDigits5[r]; ok {
				for row := 0; row < 5; row++ {
					b.Put(g[row], cx, y+row, style)
				}
				cx += tui.StringWidth(g[0])
			} else {
				b.Put(string(r), cx, y+2, style)
				cx++
			}
		} else {
			if g, ok := blendDigits3[r]; ok {
				for row := 0; row < 3; row++ {
					b.Put(g[row], cx, y+row, style)
				}
				cx += tui.StringWidth(g[0])
			} else {
				b.Put(string(r), cx, y+1, style)
				cx++
			}
		}
	}
	return rows
}
