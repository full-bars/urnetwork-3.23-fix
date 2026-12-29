package urnettools

import (
	"fmt"
	"strings"
)

// encryptionPopupLines returns the encryption breakdown for the Now popup:
// a heading, the post-quantum / classical / TLS only rows with their now and
// all time figures and units, and the parameters each kind uses. On a
// terminal too narrow for the parameter column the parameters go on one
// wrapped detail line.
func encryptionPopupLines(s *NodeSnapshot, width int, ascii bool) []string {
	rows := encryptionRows(s)
	if len(rows) == 0 {
		return nil
	}
	names := make([]string, len(rows))
	nows := make([]string, len(rows))
	alls := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Name + " " + r.Unit
		nows[i] = r.Now
		alls[i] = r.AllTime
	}
	nameW := maxEncryptionCellWidth(names)
	nowW := max(maxEncryptionCellWidth(nows), len("now"))
	allW := max(maxEncryptionCellWidth(alls), len("all time"))
	header := fmt.Sprintf("ENCRYPTION  %-*s  %*s  %*s", nameW, "", nowW, "now", allW, "all time")
	out := []string{strings.TrimRight(header, " ")}
	lines := make([]string, len(rows))
	for i := range rows {
		lines[i] = strings.TrimRight(fmt.Sprintf("%-*s  %*s  %*s", nameW, names[i], nowW, nows[i], allW, alls[i]), " ")
		out = append(out, lines[i])
	}
	wide := width <= 0
	if !wide {
		wide = true
		for i, r := range rows {
			if len(lines[i])+2+len(r.Uses) > width {
				wide = false
				break
			}
		}
	}
	if wide {
		for i, r := range rows {
			out[i+1] += "  " + r.Uses
		}
		if extra := recordedOtherCurves(s); len(extra) > 0 {
			out = append(out, "  recorded group "+strings.Join(extra, ", "))
		}
		return out
	}
	for _, ln := range wrapText(encryptionDetailLine(s), max(width-2, 1), 10, ascii) {
		out = append(out, "  "+ln)
	}
	return out
}
