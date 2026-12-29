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

func trafficPeriod(since *time.Time, approx bool) string {
	if label := lifetimeMovedSinceLabel(since, approx); label != "" {
		return label
	}
	return "start unknown"
}

// The Now panel has a single line for the two independent start dates.
func trafficStartLine(tr *SnapshotTraffic) string {
	date := func(t *time.Time, approx bool) string {
		if t == nil || t.IsZero() {
			return "?"
		}
		prefix := ""
		if approx {
			prefix = "<"
		}
		return prefix + t.Local().Format("Jan 2")
	}
	return "billed " + date(tr.LifetimeTrafficSince, false) + "  moved " + date(tr.LifetimeMovedSince, tr.LifetimeMovedSinceApprox)
}
