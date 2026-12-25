//go:build linux

package android

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

type androidData struct {
	binderDir, adbEndpoint string
}

type Backend struct {
	driver.MemRegistry[androidData]
	cfg Config
}

func New(cfg Config) *Backend {
	return &Backend{MemRegistry: driver.NewMemRegistry[androidData](driver.Android, Capabilities()), cfg: cfg.withDefaults()}
}

func (b *Backend) Doctor(_ context.Context) error {
	if b.cfg.RuntimeMode == "container" {
		if _, err := os.Stat(b.cfg.BinderfsRoot); err != nil {
			return fmt.Errorf("android container mode requires binderfs at %s: %w", b.cfg.BinderfsRoot, err)
		}
		return nil
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return fmt.Errorf("android kvm mode requires /dev/kvm: %w", err)
	}
	return nil
}

func (b *Backend) Create(_ context.Context, spec driver.Spec) (driver.Instance, error) {
	spec, err := b.PrepareSpec(spec)
	if err != nil {
		return driver.Instance{}, err
	}
	dir := filepath.Join(b.cfg.StateDir, "android", spec.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return driver.Instance{}, err
	}
	binderDir, err := BinderfsPath(b.cfg.BinderfsRoot, spec.ID)
	if err != nil {
		return driver.Instance{}, err
	}
	return b.Put(spec, "android-"+b.cfg.RuntimeMode, dir, androidData{binderDir: binderDir}), nil
}

func (b *Backend) Start(_ context.Context, id string) error { return b.SetState(id, taskstate.Running) }
func (b *Backend) Stop(_ context.Context, id string) error  { return b.SetState(id, taskstate.Stopped) }
func (b *Backend) Remove(ctx context.Context, sandboxID string, _ bool) error {
	_ = b.Stop(ctx, sandboxID)
	if dir := b.Delete(sandboxID); dir != "" {
		return os.RemoveAll(dir)
	}
	return nil
}

func (b *Backend) Call(ctx context.Context, sandboxID string, req rpc.Request) (rpc.Result, error) {
	if err := req.ValidateTool(); err != nil {
		return rpc.Result{}, err
	}
	h, err := b.Get(sandboxID)
	if err != nil {
		return rpc.Result{}, err
	}
	if h.Data.adbEndpoint == "" {
		return rpc.Result{}, fmt.Errorf("android instance %s adb loopback endpoint not initialized", sandboxID)
	}
	runADB := func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "adb", append([]string{"-s", h.Data.adbEndpoint}, args...)...).CombinedOutput()
	}
	adbOut := func(args ...string) (rpc.Result, error) {
		out, err := runADB(args...)
		return rpc.Result{Stdout: string(out)}, err
	}
	switch req.Op {
	case rpc.OpGUIScreenshot:
		out, err := runADB("exec-out", "screencap", "-p")
		if err != nil {
			return rpc.Result{Stderr: string(out)}, err
		}
		payload, _ := json.Marshal(rpc.GUIScreenshotResult{Format: "png", Data: out})
		return rpc.Result{Data: payload}, nil
	case rpc.OpGUITouch:
		var t rpc.GUITouchRequest
		_ = json.Unmarshal(req.Data, &t)
		args, err := FormatTouchArgs(t)
		if err != nil {
			return rpc.Result{}, err
		}
		return adbOut(append([]string{"shell"}, args...)...)
	case rpc.OpGUIUITree:
		var q rpc.GUIUITreeRequest
		_ = json.Unmarshal(req.Data, &q)
		_, _ = runADB("shell", "uiautomator", "dump", "/sdcard/basalt-ui.xml")
		xmlRaw, err := runADB("exec-out", "cat", "/sdcard/basalt-ui.xml")
		if err != nil {
			return rpc.Result{}, err
		}
		tree, err := ParseUIAutomatorXML(xmlRaw, q.MaxDepth)
		if err != nil {
			return rpc.Result{}, err
		}
		data, _ := json.Marshal(tree)
		return rpc.Result{Data: data}, nil
	case rpc.OpMobileApp:
		var a rpc.MobileAppRequest
		_ = json.Unmarshal(req.Data, &a)
		if a.Action == "install" {
			return adbOut("install", "-r", a.APKPath)
		}
		if err := ValidatePackageName(a.Package); err != nil {
			return rpc.Result{}, err
		}
		switch a.Action {
		case "launch":
			return adbOut("shell", "monkey", "-p", a.Package, "-c", "android.intent.category.LAUNCHER", "1")
		case "stop":
			return adbOut("shell", "am", "force-stop", a.Package)
		case "uninstall":
			return adbOut("uninstall", a.Package)
		}
	case rpc.OpMobileSensor:
		var s rpc.MobileSensorRequest
		_ = json.Unmarshal(req.Data, &s)
		args, err := FormatSensorArgs(s)
		if err != nil {
			return rpc.Result{}, err
		}
		return adbOut(append([]string{"shell"}, args...)...)
	}
	return rpc.Result{}, rpc.ErrUnknownTool
}
