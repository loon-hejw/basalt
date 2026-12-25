//go:build windows

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var (
	user32         = syscall.NewLazyDLL("user32.dll")
	procSetCursor  = user32.NewProc("SetCursorPos")
	procMouseEvent = user32.NewProc("mouse_event")
)

const (
	mouseEventLeftDown  = 0x0002
	mouseEventLeftUp    = 0x0004
	mouseEventRightDown = 0x0008
	mouseEventRightUp   = 0x0010
	maxMessageBytes     = 12 << 20
)

type rpcRequest struct {
	Op      string   `json:"op"`
	Args    []string `json:"args,omitempty"`
	Path    string   `json:"path,omitempty"`
	Data    []byte   `json:"data,omitempty"`
	Timeout int      `json:"timeout_seconds,omitempty"`
}

type rpcResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	TimedOut bool   `json:"timed_out"`
	Data     []byte `json:"data,omitempty"`
	Error    string `json:"error,omitempty"`
}

func main() {
	listen := flag.String("listen", "127.0.0.1:7000", "Loopback or viosock bridge listen address")
	workspace := flag.String("workspace", `C:\workspace`, "Sandbox workspace directory")
	flag.Parse()
	_ = os.MkdirAll(*workspace, 0755)
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("listen %s: %v", *listen, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /call", func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, maxMessageBytes)).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		res, err := handleWindowsRPC(r.Context(), *workspace, req)
		if err != nil {
			res.Error = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
	log.Printf("basalt-guest-windows listening on %s (workspace=%s)", *listen, *workspace)
	if err := (&http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}).Serve(l); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func runPowerShell(ctx context.Context, script string) ([]byte, error) {
	return exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
}

func mouseEvents(flags ...uintptr) {
	for _, f := range flags {
		_, _, _ = procMouseEvent.Call(f, 0, 0, 0, 0)
	}
}

func handleWindowsRPC(ctx context.Context, workspace string, req rpcRequest) (rpcResult, error) {
	switch req.Op {
	case "health":
		return rpcResult{Stdout: "ok"}, nil
	case "exec":
		if len(req.Args) == 0 {
			return rpcResult{}, fmt.Errorf("empty args")
		}
		cctx, cancel := context.WithTimeout(ctx, time.Duration(cmp.Or(req.Timeout, 120))*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, req.Args[0], req.Args[1:]...)
		cmd.Dir = workspace
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			code = 1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
		}
		return rpcResult{ExitCode: code, Stdout: string(out), TimedOut: cctx.Err() == context.DeadlineExceeded}, nil
	case "read":
		data, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(req.Path)))
		return rpcResult{Data: data}, err
	case "write":
		p := filepath.Join(workspace, filepath.FromSlash(req.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return rpcResult{}, err
		}
		return rpcResult{}, os.WriteFile(p, req.Data, 0644)
	case "gui_pointer":
		var p struct {
			Action   string `json:"action"`
			X, Y     int    `json:"x"`
			ToX, ToY int    `json:"to_x,omitempty"`
		}
		if err := json.Unmarshal(req.Data, &p); err != nil {
			return rpcResult{}, err
		}
		_, _, _ = procSetCursor.Call(uintptr(p.X), uintptr(p.Y))
		switch p.Action {
		case "click":
			mouseEvents(mouseEventLeftDown, mouseEventLeftUp)
		case "double_click":
			mouseEvents(mouseEventLeftDown, mouseEventLeftUp, mouseEventLeftDown, mouseEventLeftUp)
		case "right_click":
			mouseEvents(mouseEventRightDown, mouseEventRightUp)
		case "drag":
			mouseEvents(mouseEventLeftDown)
			_, _, _ = procSetCursor.Call(uintptr(p.ToX), uintptr(p.ToY))
			mouseEvents(mouseEventLeftUp)
		}
		return rpcResult{}, nil
	case "gui_keyboard":
		var k struct {
			Action string   `json:"action"`
			Text   string   `json:"text,omitempty"`
			Key    string   `json:"key,omitempty"`
			Keys   []string `json:"keys,omitempty"`
		}
		if err := json.Unmarshal(req.Data, &k); err != nil {
			return rpcResult{}, err
		}
		if k.Action == "type_text" {
			ps := fmt.Sprintf(`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.SendKeys]::SendWait(%q)`, escapeSendKeys(k.Text))
			if out, err := runPowerShell(ctx, ps); err != nil {
				return rpcResult{Stderr: string(out)}, err
			}
		}
		return rpcResult{}, nil
	case "gui_screenshot":
		out, err := runPowerShell(ctx, `Add-Type -AssemblyName System.Windows.Forms,System.Drawing; $b=[System.Windows.Forms.Screen]::PrimaryScreen.Bounds; $bmp=New-Object System.Drawing.Bitmap($b.Width,$b.Height); $g=[System.Drawing.Graphics]::FromImage($bmp); $g.CopyFromScreen($b.Location,[System.Drawing.Point]::Empty,$b.Size); $ms=New-Object System.IO.MemoryStream; $bmp.Save($ms,[System.Drawing.Imaging.ImageFormat]::Png); [Convert]::ToBase64String($ms.ToArray())`)
		if err != nil {
			return rpcResult{Stderr: string(out)}, err
		}
		return rpcResult{Stdout: strings.TrimSpace(string(out))}, nil
	case "gui_ui_tree":
		out, err := runPowerShell(ctx, `Add-Type -AssemblyName UIAutomationClient; $root=[System.Windows.Automation.AutomationElement]::RootElement; $kids=$root.FindAll([System.Windows.Automation.TreeScope]::Children,[System.Windows.Automation.Condition]::TrueCondition); $arr=@(); foreach($k in $kids){ $r=$k.Current.BoundingRectangle; $arr+=@{role=$k.Current.ControlType.ProgrammaticName;name=$k.Current.Name;bounds=@{x=[int]$r.X;y=[int]$r.Y;width=[int]$r.Width;height=[int]$r.Height}} }; @{role='desktop';name='Windows';children=$arr} | ConvertTo-Json -Depth 6 -Compress`)
		if err != nil {
			return rpcResult{Stderr: string(out)}, err
		}
		return rpcResult{Data: out}, nil
	default:
		return rpcResult{}, fmt.Errorf("unknown tool %q", req.Op)
	}
}

func escapeSendKeys(s string) string {
	return strings.NewReplacer("{", "{{}", "}", "{}}", "+", "{+}", "^", "{^}", "%", "{%}", "~", "{~}", "(", "{(}", ")", "{)}").Replace(s)
}
