// Package procman manages a session's resumable child processes.
package procman

import "errors"

var ErrNotFound = errors.New("process not found")
var ErrCapacity = errors.New("session process capacity reached")

type Info struct {
	ID       string `json:"process_id"`
	State    string `json:"state"`
	PTY      bool   `json:"pty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
	Error    string `json:"error,omitempty"`
}

type Frame struct {
	Channel string `json:"channel"`
	Offset  int64  `json:"offset"`
	Data    []byte `json:"data"`
}

type Page struct {
	Info
	Earliest  int64   `json:"earliest"`
	Next      int64   `json:"next"`
	End       int64   `json:"end"`
	Truncated bool    `json:"truncated"`
	Frames    []Frame `json:"frames"`
}

const MaxRead = 64 << 10
const MaxHandles = 16

type output struct {
	bytes, channels []byte
	start, end      int64
	window, limit   int
	truncated       bool
}

var channelNames = [...]string{"stdout", "stderr", "pty"}

func (b *output) append(channel byte, data []byte) {
	if b.limit > 0 && int64(len(data)) > int64(b.limit)-b.end {
		b.truncated = true
		data = data[:int64(b.limit)-b.end]
	}
	if len(data) == 0 {
		return
	}
	newEnd := b.end + int64(len(data))
	required := int(min(int64(b.window), newEnd-b.start))
	if required > len(b.bytes) {
		size := min(b.window, max(required, max(4096, len(b.bytes)*2)))
		b.allocate(size)
	}
	if len(data) > b.window {
		data = data[len(data)-b.window:]
	}
	pos := int((newEnd - int64(len(data))) % int64(len(b.bytes)))
	for len(data) > 0 {
		n := copy(b.bytes[pos:], data)
		for i := range n {
			b.channels[pos+i] = channel
		}
		data = data[n:]
		pos = 0
	}
	b.end = newEnd
	b.start = max(b.start, b.end-int64(b.window))
}

// Keep absolute byte positions when the backing ring grows after eviction.
func (b *output) allocate(size int) {
	data, tags := make([]byte, size), make([]byte, size)
	for at := b.start; at < b.end; {
		old := int(at % int64(len(b.bytes)))
		next := int(at % int64(size))
		n := min(len(b.bytes)-old, size-next, int(b.end-at))
		copy(data[next:next+n], b.bytes[old:old+n])
		copy(tags[next:next+n], b.channels[old:old+n])
		at += int64(n)
	}
	b.bytes, b.channels = data, tags
}

func (b *output) discard() {
	b.bytes, b.channels = nil, nil
	b.start = b.end
}

func (b *output) page(info Info, offset int64) Page {
	p := Page{Info: info, Earliest: b.start, Next: max(offset, b.start), End: b.end, Truncated: b.truncated || offset < b.start, Frames: []Frame{}}
	stop := min(p.End, p.Next+MaxRead)
	for p.Next < stop && len(p.Frames) < 256 {
		start := p.Next
		index := int(start % int64(len(b.bytes)))
		ch := b.channels[index]
		end := min(len(b.bytes), index+int(stop-start))
		last := index + 1
		for last < end && b.channels[last] == ch {
			last++
		}
		data := b.bytes[index:last]
		if n := len(p.Frames); n > 0 && p.Frames[n-1].Channel == channelNames[ch] {
			p.Frames[n-1].Data = append(p.Frames[n-1].Data, data...)
		} else {
			p.Frames = append(p.Frames, Frame{channelNames[ch], start, append([]byte(nil), data...)})
		}
		p.Next += int64(len(data))
	}
	return p
}
