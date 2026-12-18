package cpuwindow

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
)

var errProfile = errors.New("invalid CPU profile")

type field struct {
	num, wire uint64
	value     uint64
	data      []byte
}

func fields(b []byte) ([]field, error) {
	var out []field
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 || tag>>3 == 0 {
			return nil, errProfile
		}
		b = b[n:]
		f := field{num: tag >> 3, wire: tag & 7}
		switch f.wire {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, errProfile
			}
			f.value = v
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return nil, errProfile
			}
			b = b[8:]
		case 2:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, errProfile
			}
			b = b[n:]
			if v > uint64(len(b)) {
				return nil, errProfile
			}
			f.data = b[:int(v)]
			b = b[int(v):]
		case 5:
			if len(b) < 4 {
				return nil, errProfile
			}
			b = b[4:]
		default:
			return nil, errProfile
		}
		out = append(out, f)
	}
	return out, nil
}
func packed(b []byte) ([]uint64, error) {
	var v []uint64
	for len(b) > 0 {
		x, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, errProfile
		}
		v = append(v, x)
		b = b[n:]
	}
	return v, nil
}
func parseProfile(compressed []byte) ([]Sample, int, int, error) {
	z, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, 0, 0, err
	}
	defer z.Close()
	b, err := io.ReadAll(io.LimitReader(z, (4<<20)+1))
	if err != nil || len(b) > 4<<20 {
		return nil, 0, 0, errProfile
	}
	fs, err := fields(b)
	if err != nil {
		return nil, 0, 0, err
	}
	var stringsTable []string
	funcs := map[uint64]uint64{}
	locations := map[uint64][]uint64{}
	var raw [][]byte
	var sampleTypes [][]byte
	for _, f := range fs {
		switch f.num {
		case 1:
			sampleTypes = append(sampleTypes, f.data)
		case 2:
			raw = append(raw, f.data)
		case 4:
			x, e := fields(f.data)
			if e != nil {
				return nil, 0, 0, e
			}
			var id uint64
			var ids []uint64
			for _, a := range x {
				if a.num == 1 {
					id = a.value
				}
				if a.num == 4 {
					line, e := fields(a.data)
					if e != nil {
						return nil, 0, 0, e
					}
					for _, v := range line {
						if v.num == 1 {
							ids = append(ids, v.value)
						}
					}
				}
			}
			locations[id] = ids
		case 5:
			x, e := fields(f.data)
			if e != nil {
				return nil, 0, 0, e
			}
			var id, name uint64
			for _, a := range x {
				if a.num == 1 {
					id = a.value
				}
				if a.num == 2 {
					name = a.value
				}
			}
			funcs[id] = name
		case 6:
			stringsTable = append(stringsTable, string(f.data))
		}
	}
	cpuIndex, countIndex := -1, -1
	for i, t := range sampleTypes {
		x, e := fields(t)
		if e != nil {
			return nil, 0, 0, e
		}
		var typ, unit uint64
		for _, a := range x {
			if a.num == 1 {
				typ = a.value
			}
			if a.num == 2 {
				unit = a.value
			}
		}
		if typ < uint64(len(stringsTable)) && unit < uint64(len(stringsTable)) {
			if stringsTable[typ] == "cpu" && stringsTable[unit] == "nanoseconds" {
				cpuIndex = i
			}
			if stringsTable[typ] == "samples" {
				countIndex = i
			}
		}
	}
	if cpuIndex < 0 || countIndex < 0 {
		return nil, 0, 0, errProfile
	}
	var samples []Sample
	count, lost := 0, 0
	for _, r := range raw {
		x, e := fields(r)
		if e != nil {
			return nil, 0, 0, e
		}
		var ids, vals []uint64
		for _, a := range x {
			if a.num == 1 || a.num == 2 {
				var v []uint64
				if a.wire == 2 {
					v, e = packed(a.data)
				} else if a.wire == 0 {
					v = []uint64{a.value}
				} else {
					e = errProfile
				}
				if e != nil {
					return nil, 0, 0, e
				}
				if a.num == 1 {
					ids = append(ids, v...)
				} else {
					vals = append(vals, v...)
				}
			}
		}
		if cpuIndex >= len(vals) || countIndex >= len(vals) || int64(vals[cpuIndex]) < 0 || int64(vals[countIndex]) < 0 {
			return nil, 0, 0, errProfile
		}
		s := Sample{Nanos: int64(vals[cpuIndex])}
		isLost := false
		for _, id := range ids {
			for _, fn := range locations[id] {
				name, ok := funcs[fn]
				if !ok || name >= uint64(len(stringsTable)) {
					return nil, 0, 0, errProfile
				}
				frame := stringsTable[name]
				s.Stack = append(s.Stack, frame)
				if frame == "runtime/pprof.lostProfileEvent" {
					isLost = true
				}
			}
		}
		n := int(vals[countIndex])
		count += n
		if isLost {
			lost += n
		}
		samples = append(samples, s)
	}
	return samples, count, lost, nil
}
