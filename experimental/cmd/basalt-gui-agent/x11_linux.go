//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/rpc"
)

func runX11(ctx context.Context, display, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	return cmd.CombinedOutput()
}

func handleGUICall(ctx context.Context, display string, req rpc.Request) (rpc.Result, error) {
	switch req.Op {
	case rpc.OpGUIScreenshot:
		tmp, err := os.CreateTemp("", "basalt-shot-*.png")
		if err != nil {
			return rpc.Result{}, err
		}
		path := tmp.Name()
		_ = tmp.Close()
		defer os.Remove(path)
		if out, err := runX11(ctx, display, "scrot", "-o", path); err != nil {
			return rpc.Result{}, fmt.Errorf("scrot failed: %v (%s)", err, string(out))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return rpc.Result{}, err
		}
		payload, _ := json.Marshal(rpc.GUIScreenshotResult{Format: "png", Data: data})
		return rpc.Result{Data: payload}, nil
	case rpc.OpGUIPointer:
		var p rpc.GUIPointerRequest
		_ = json.Unmarshal(req.Data, &p)
		args := []string{"mousemove", "--sync", strconv.Itoa(p.X), strconv.Itoa(p.Y)}
		switch p.Action {
		case "move":
		case "click":
			args = append(args, "click", "1")
		case "double_click":
			args = append(args, "click", "--repeat", "2", "1")
		case "right_click":
			args = append(args, "click", "3")
		case "drag":
			args = append(args, "mousedown", "1", "mousemove", "--sync", strconv.Itoa(p.ToX), strconv.Itoa(p.ToY), "mouseup", "1")
		case "scroll":
			btn := "5"
			if p.DeltaY < 0 {
				btn = "4"
			}
			args = append(args, "click", btn)
		default:
			return rpc.Result{}, nil
		}
		_, err := runX11(ctx, display, "xdotool", args...)
		return rpc.Result{}, err
	case rpc.OpGUIKeyboard:
		var k rpc.GUIKeyboardRequest
		_ = json.Unmarshal(req.Data, &k)
		var args []string
		switch k.Action {
		case "type_text":
			args = []string{"type", "--clearmodifiers", "--delay", "12", "--", k.Text}
		case "key_press":
			args = []string{"key", "--clearmodifiers", k.Key}
		case "hotkey":
			args = []string{"key", "--clearmodifiers", strings.Join(k.Keys, "+")}
		default:
			return rpc.Result{}, nil
		}
		_, err := runX11(ctx, display, "xdotool", args...)
		return rpc.Result{}, err
	case rpc.OpGUIClipboard:
		var c rpc.GUIClipboardRequest
		_ = json.Unmarshal(req.Data, &c)
		if c.Action == "get" {
			out, err := runX11(ctx, display, "xclip", "-o", "-selection", "clipboard")
			return rpc.Result{Stdout: string(out)}, err
		}
		cmd := exec.CommandContext(ctx, "xclip", "-i", "-selection", "clipboard")
		cmd.Env = append(os.Environ(), "DISPLAY="+display)
		cmd.Stdin = strings.NewReader(c.Text)
		return rpc.Result{}, cmd.Run()
	case rpc.OpGUIUITree:
		data, _ := json.Marshal(rpc.UINode{Role: "desktop", Name: "X11:" + display})
		return rpc.Result{Data: data}, nil
	default:
		return rpc.Result{}, fmt.Errorf("unsupported linux gui op %q", req.Op)
	}
}
