package cpuwindow

import "math"

type RuntimeDelta struct{ TotalSec, IdleSec, GCSec, ScavengeSec, UserSec float64 }
type Result struct {
	Rows             [9]int
	Samples, Lost    int
	Truncated, Valid bool
}

func Aggregate(samples []Sample, d RuntimeDelta, lost int, truncated bool) Result {
	r := Result{Samples: len(samples), Lost: lost, Truncated: truncated}
	values := []float64{d.TotalSec, d.IdleSec, d.GCSec, d.ScavengeSec, d.UserSec}
	for _, v := range values {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return r
		}
	}
	sum := d.IdleSec + d.GCSec + d.ScavengeSec + d.UserSec
	if d.TotalSec == 0 || sum == 0 || math.Abs(sum-d.TotalSec) > d.TotalSec*.25 {
		return r
	}
	var weights [9]float64
	var total float64
	for _, s := range samples {
		c := Classify(s.Stack)
		if s.Nanos < 0 {
			return r
		}
		if c != GC {
			weights[c] += float64(s.Nanos)
			total += float64(s.Nanos)
		}
	}
	var amounts [9]float64
	amounts[GC] = d.GCSec + d.ScavengeSec
	amounts[Idle] = d.IdleSec
	if total == 0 {
		amounts[Other] += d.UserSec
	} else {
		for i, w := range weights {
			amounts[i] += d.UserSec * w / total
		}
	}
	var rem [9]float64
	count := 0
	for i, v := range amounts {
		x := 1000 * v / sum
		r.Rows[i] = int(math.Floor(x))
		rem[i] = x - float64(r.Rows[i])
		count += r.Rows[i]
	}
	for count < 1000 {
		best := 0
		for i := 1; i < len(rem); i++ {
			if rem[i] > rem[best] {
				best = i
			}
		}
		r.Rows[best]++
		rem[best] = -1
		count++
	}
	r.Valid = true
	return r
}
