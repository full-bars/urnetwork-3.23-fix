package cpuwindow

type Row struct {
	Class  string `json:"class"`
	Tenths int    `json:"tenths"`
}
type Reply struct {
	State     string `json:"state"`
	AgeMS     int64  `json:"age_ms"`
	Samples   int    `json:"samples"`
	Lost      int    `json:"lost"`
	Truncated bool   `json:"truncated"`
	Rows      []Row  `json:"rows"`
}

var classNames = [...]string{"h3", "h1", "tls", "proxy_dial", "extender", "contracts", "gc", "idle", "other"}

func (r Result) Reply(state string, ageMs int64) Reply {
	switch state {
	case "ok", "warming", "busy", "unavailable":
	default:
		state = "unavailable"
	}
	if state == "ok" && !r.Valid {
		state = "unavailable"
	}
	out := Reply{State: state, AgeMS: ageMs, Samples: r.Samples, Lost: r.Lost, Truncated: r.Truncated, Rows: make([]Row, 0, len(classNames))}
	if r.Valid {
		for i, name := range classNames {
			out.Rows = append(out.Rows, Row{Class: name, Tenths: r.Rows[i]})
		}
	}
	return out
}
