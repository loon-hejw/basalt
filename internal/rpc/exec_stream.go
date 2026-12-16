package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

const ExecStreamType = "application/vnd.basalt.exec-ndjson"

func (r Request) Streaming() bool {
	return r.Op == OpExec && (r.Stdout != nil || r.Stderr != nil)
}

// ServeExecStream shares Stage's ordered, flushed channel frames. The terminal
// frame carries the caller's full bounded result, including truncation and timeout.
func ServeExecStream(ctx context.Context, w http.ResponseWriter, run func(context.Context, io.Writer, io.Writer) any) {
	w.Header().Set("Content-Type", ExecStreamType)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	o := &output{w: w, cancel: cancel}
	result := run(ctx, channel{o, "stdout"}, channel{o, "stderr"})
	b, err := json.Marshal(result)
	if err == nil {
		_ = o.send(frame{Channel: "result", Result: b})
	}
}

// StreamTool propagates admission errors as HTTP errors until the first frame.
func StreamTool(ctx context.Context, w http.ResponseWriter, run func(context.Context, io.Writer, io.Writer) (Result, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.Header().Set("Content-Type", ExecStreamType)
	out := &output{w: w, cancel: cancel}
	res, err := run(ctx, channel{out, "stdout"}, channel{out, "stderr"})
	out.mu.Lock()
	defer out.mu.Unlock()
	if err != nil {
		if !out.sent {
			out.closed = true
			return err
		}
		res.Error = err.Error()
		res.OutcomeUnknown = true
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	if err = out.sendLocked(frame{Channel: "result", Result: b}); err != nil {
		// A partial write may already have committed the HTTP status and bytes.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func ReadExecStream(r io.Reader, stdout, stderr io.Writer, result any) error {
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 32<<10), MaxMessage)
	for lines.Scan() {
		var f frame
		if err := json.Unmarshal(lines.Bytes(), &f); err != nil {
			return err
		}
		var dest io.Writer
		switch f.Channel {
		case "stdout":
			dest = stdout
		case "stderr":
			dest = stderr
		case "result":
			if len(f.Result) == 0 || string(f.Result) == "null" {
				return errors.New("exec outcome unknown: missing terminal result")
			}
			return json.Unmarshal(f.Result, result)
		default:
			return fmt.Errorf("unexpected exec stream channel %q", f.Channel)
		}
		if dest != nil {
			if _, err := dest.Write(f.Data); err != nil {
				return err
			}
		}
	}
	return errors.Join(errors.New("exec outcome unknown after disconnect; command was not replayed"), lines.Err())
}
