package urnettools

import "time"

func lifetimeMovedSinceLabel(since *time.Time, approx bool) string {
	if since == nil || since.IsZero() {
		return ""
	}
	prefix := "since "
	if approx {
		prefix += "before "
	}
	return prefix + since.Local().Format("Jan 2")
}
