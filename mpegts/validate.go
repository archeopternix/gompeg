package mpegts

import (
	"fmt"
	"io"
	"iter"

	"github.com/archeopternix/gompeg/mp2"
	"github.com/archeopternix/gompeg/mpeg2"
)

// A pull iterator lets the existing ES parsers wait for another PES fragment
// without treating that boundary as EOF, buffering a GOP, or running a pipeline.
type fragmentReader struct {
	data         []byte
	eof, stopped bool
	yield        func(error) bool
}

func (r *fragmentReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	for len(r.data) == 0 {
		if r.eof || r.stopped {
			return 0, io.EOF
		}
		if !r.yield(nil) {
			r.stopped = true
			return 0, io.EOF
		}
	}
	n := copy(dst, r.data)
	r.data = r.data[n:]
	return n, nil
}

type validator struct {
	r           fragmentReader
	next        func() (error, bool)
	stop        func()
	err         error
	firstSize   int64
	endVerified bool
	feeds       int64
}

func newValidator(kind uint8, independent bool) *validator {
	v := &validator{}
	v.next, v.stop = iter.Pull(func(yield func(error) bool) {
		v.r.yield = yield
		var count int64
		var err error
		if kind == 2 {
			r := mpeg2.NewGOPReader(&v.r)
			for {
				g, e := r.NextGOP()
				if e != nil {
					err = e
					break
				}
				if independent && count == 0 && g.Safety != mpeg2.CutSafe && g.Size != v.firstSize {
					err = fmt.Errorf("first GOP is %s: %s", g.Safety, g.SafetyReason)
					break
				}
				if independent && !g.Complete && !v.endVerified {
					err = fmt.Errorf("final GOP boundary is unverified: %s", g.SafetyReason)
					break
				}
				// Even whole-stream copying must not accept half a field pair.
				for _, p := range g.Pictures {
					if p.Coding.Structure != mpeg2.FramePicture && p.PairIndex < 0 {
						err = fmt.Errorf("unpaired video field at elementary offset %d", p.Offset)
						break
					}
				}
				if err != nil {
					break
				}
				count++
			}
		} else {
			r := mp2.NewReader(&v.r)
			for {
				_, e := r.NextFrame()
				if e != nil {
					err = e
					break
				}
				count++
			}
		}
		if v.r.stopped {
			return
		}
		if err == io.EOF {
			err = nil
			if count == 0 {
				err = fmt.Errorf("no complete media units: %w", io.ErrUnexpectedEOF)
			}
		}
		if err != nil {
			yield(err)
		}
	})
	// Suspend at the first request for bytes.
	_, _ = v.next()
	return v
}

func (v *validator) feed(data []byte) error {
	if v.err != nil {
		return v.err
	}
	if len(data) == 0 {
		return nil
	}
	v.r.data = data
	v.endVerified = false
	v.feeds++
	err, ok := v.next()
	if !ok {
		err = fmt.Errorf("elementary parser ended before the transport stream")
	}
	v.err = err
	return err
}

func (v *validator) finish() error {
	if v.err != nil {
		return v.err
	}
	v.r.eof = true
	err, _ := v.next()
	v.err = err
	return err
}

func (v *validator) close() { v.stop(); v.r.data = nil }
