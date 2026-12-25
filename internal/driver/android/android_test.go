package android

import (
	"slices"
	"testing"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

func TestParseUIAutomatorXML(t *testing.T) {
	const sample = `<?xml version="1.0" encoding="UTF-8"?><hierarchy rotation="0"><node index="0" text="" resource-id="android:id/content" class="android.widget.FrameLayout" bounds="[0,0][1080,2400]" clickable="false" focused="false"><node index="0" text="Sign In" resource-id="com.demo:id/btn_login" class="android.widget.Button" bounds="[100,800][980,940]" clickable="true" focused="true" /></node></hierarchy>`
	tree, err := ParseUIAutomatorXML([]byte(sample), 8)
	if err != nil || len(tree.Children) != 1 || len(tree.Children[0].Children) != 1 {
		t.Fatalf("ParseUIAutomatorXML: %+v (%v)", tree, err)
	}
	btn := tree.Children[0].Children[0]
	if btn.Name != "Sign In" || !btn.Clickable || !btn.Focused || btn.Bounds != (rpc.Rect{X: 100, Y: 800, Width: 880, Height: 140}) {
		t.Fatalf("unexpected button: %+v", btn)
	}
}

func TestADBCommandSanitizationAndDriverValidate(t *testing.T) {
	if args, err := FormatTouchArgs(rpc.GUITouchRequest{Action: "tap", X: 540, Y: 1200}); err != nil || !slices.Equal(args, []string{"input", "tap", "540", "1200"}) {
		t.Fatalf("unexpected tap args: %v err=%v", args, err)
	}
	if err := ValidatePackageName("com.example.shop_app"); err != nil {
		t.Fatalf("expected valid package, got %v", err)
	}
	if err := ValidatePackageName("com.example;rm -rf /"); err == nil {
		t.Fatal("expected shell injection package to fail")
	}
	if p, err := BinderfsPath("/dev/binderfs", "sb123"); err != nil || p != "/dev/binderfs/basalt-sb123" {
		t.Fatalf("unexpected binderfs path: %q err=%v", p, err)
	}
	if err := driver.Validate(driver.Android, Capabilities(), driver.Spec{Driver: driver.Android, Mode: driver.ModeSession, Network: driver.NetEgress, CPUs: 2, MemoryMiB: 2048}); err != nil {
		t.Fatalf("driver.Validate android failed: %v", err)
	}
}
