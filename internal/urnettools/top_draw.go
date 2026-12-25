package urnettools

import (
	"fmt"
	"runtime/debug"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// topDrawn is the drawer's report that it is idle: the terminal size, and what
// the last job returned.
type topDrawn struct {
	w, h   int
	notice string
	err    error
}

// topDrawer makes the screen calls that write to the terminal, on its own
// goroutine. A terminal that reads slowly or not at all then holds up drawing
// alone, and the loop goes on polling and reading keys. One job is in flight at
// a time, and the loop skips the frames in between.
//
// idle, w and h belong to the loop goroutine. While idle is true the drawer is
// waiting for a job and touches the screen in no way.
type topDrawer struct {
	jobs  chan func() string
	ready chan topDrawn
	idle  bool
	w, h  int

	scr      tcellui.Screen
	mouse    bool
	mouseSet bool
}

func startTopDrawer(scr tcellui.Screen) *topDrawer {
	d := &topDrawer{jobs: make(chan func() string), ready: make(chan topDrawn, 1), scr: scr}
	go d.run()
	return d
}

func (d *topDrawer) run() {
	defer close(d.ready)
	// A panic here would kill the process with the terminal still in raw mode.
	defer func() {
		if r := recover(); r != nil {
			d.ready <- topDrawn{err: fmt.Errorf("terminal draw panicked: %v\n%s", r, debug.Stack())}
		}
	}()
	notice := ""
	for {
		w, h := d.scr.Size()
		d.ready <- topDrawn{w: w, h: h, notice: notice}
		job, ok := <-d.jobs
		if !ok {
			return
		}
		notice = job()
	}
}

// took records a report read from ready and returns the notice it carries.
func (d *topDrawer) took(r topDrawn, open bool) (string, error) {
	if !open {
		return "", fmt.Errorf("terminal drawing stopped")
	}
	if r.err != nil {
		return "", r.err
	}
	d.idle, d.w, d.h = true, r.w, r.h
	return r.notice, nil
}

// wait blocks until the drawer is idle, for a caller that needs the terminal to
// itself.
func (d *topDrawer) wait() error {
	if d.idle {
		return nil
	}
	r, open := <-d.ready
	_, err := d.took(r, open)
	return err
}

// do hands the idle drawer a job. The job returns a notice for the loop to
// show, or nothing.
func (d *topDrawer) do(job func() string) {
	d.idle = false
	d.jobs <- job
}

// draw shows a copy of b, so the loop keeps its own frame.
func (d *topDrawer) draw(b *tui.Buffer, mouse bool) {
	frame := b.Clone()
	d.do(func() string {
		if !d.mouseSet || mouse != d.mouse {
			d.scr.SetMouse(mouse)
			d.mouse, d.mouseSet = mouse, true
		}
		d.scr.Draw(frame)
		return ""
	})
}

// stop lets the job in flight finish and ends the goroutine, so the terminal is
// restored only after the last frame has left.
func (d *topDrawer) stop() {
	close(d.jobs)
	for range d.ready {
	}
}
