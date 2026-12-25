package rpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	OpGUIScreenshot = "gui_screenshot"
	OpGUIPointer    = "gui_pointer"
	OpGUIKeyboard   = "gui_keyboard"
	OpGUITouch      = "gui_touch"
	OpGUIUITree     = "gui_ui_tree"
	OpGUIClipboard  = "gui_clipboard"
	OpMobileApp     = "mobile_app"
	OpMobileSensor  = "mobile_sensor"
)

func IsGUIOp(op string) bool {
	return slices.Contains([]string{OpGUIScreenshot, OpGUIPointer, OpGUIKeyboard, OpGUITouch, OpGUIUITree, OpGUIClipboard, OpMobileApp, OpMobileSensor}, op)
}

type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type UINode struct {
	Role      string   `json:"role"`
	Name      string   `json:"name,omitempty"`
	Value     string   `json:"value,omitempty"`
	Bounds    Rect     `json:"bounds"`
	Focused   bool     `json:"focused,omitempty"`
	Clickable bool     `json:"clickable,omitempty"`
	Children  []UINode `json:"children,omitempty"`
}

type GUIScreenshotRequest struct {
	Format  string  `json:"format,omitempty"`
	Quality int     `json:"quality,omitempty"`
	Scale   float64 `json:"scale,omitempty"`
}

type GUIScreenshotResult struct {
	Format string `json:"format"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Data   []byte `json:"data"`
}

type GUIPointerRequest struct {
	Action string `json:"action"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	ToX    int    `json:"to_x,omitempty"`
	ToY    int    `json:"to_y,omitempty"`
	Button string `json:"button,omitempty"`
	DeltaX int    `json:"delta_x,omitempty"`
	DeltaY int    `json:"delta_y,omitempty"`
}

type GUIKeyboardRequest struct {
	Action string   `json:"action"`
	Text   string   `json:"text,omitempty"`
	Key    string   `json:"key,omitempty"`
	Keys   []string `json:"keys,omitempty"`
}

type GUITouchRequest struct {
	Action     string `json:"action"`
	X          int    `json:"x,omitempty"`
	Y          int    `json:"y,omitempty"`
	ToX        int    `json:"to_x,omitempty"`
	ToY        int    `json:"to_y,omitempty"`
	DurationMS int    `json:"duration_ms,omitempty"`
	KeyCode    int    `json:"key_code,omitempty"`
}

type GUIUITreeRequest struct {
	MaxDepth         int  `json:"max_depth,omitempty"`
	IncludeInvisible bool `json:"include_invisible,omitempty"`
}

type GUIClipboardRequest struct {
	Action string `json:"action"`
	Text   string `json:"text,omitempty"`
}

type MobileAppRequest struct {
	Action  string `json:"action"`
	Package string `json:"package,omitempty"`
	APKPath string `json:"apk_path,omitempty"`
}

type MobileSensorRequest struct {
	Sensor    string  `json:"sensor"`
	Latitude  float64 `json:"latitude,omitempty"`
	Longitude float64 `json:"longitude,omitempty"`
	Altitude  float64 `json:"altitude,omitempty"`
	Rotation  int     `json:"rotation,omitempty"`
}

func decodeGUI[T any](r Request, allowEmpty bool, check func(*T) error) error {
	if allowEmpty && len(r.Data) == 0 {
		return nil
	}
	var req T
	if err := json.Unmarshal(r.Data, &req); err != nil {
		return fmt.Errorf("invalid %s payload: %w", r.Op, err)
	}
	return check(&req)
}

func validCoords(vals ...int) bool {
	for _, v := range vals {
		if v < 0 || v > 16384 {
			return false
		}
	}
	return true
}

func (r Request) validateGUI() error {
	if len(r.Data) > 1<<20 {
		return errors.New("gui request payload exceeds 1 MiB")
	}
	switch r.Op {
	case OpGUIScreenshot:
		return decodeGUI(r, true, func(req *GUIScreenshotRequest) error {
			if req.Format != "" && req.Format != "png" && req.Format != "webp" {
				return fmt.Errorf("unsupported screenshot format %q", req.Format)
			}
			if req.Quality < 0 || req.Quality > 100 {
				return errors.New("screenshot quality must be 0..100")
			}
			if req.Scale < 0 || req.Scale > 1.0 {
				return errors.New("screenshot scale must be 0..1.0")
			}
			return nil
		})
	case OpGUIPointer:
		return decodeGUI(r, false, func(req *GUIPointerRequest) error {
			if !slices.Contains([]string{"click", "double_click", "right_click", "move", "drag", "scroll"}, req.Action) {
				return fmt.Errorf("unsupported pointer action %q", req.Action)
			}
			if !validCoords(req.X, req.Y, req.ToX, req.ToY) {
				return errors.New("pointer coordinates out of bounds (0..16384)")
			}
			return nil
		})
	case OpGUIKeyboard:
		return decodeGUI(r, false, func(req *GUIKeyboardRequest) error {
			switch req.Action {
			case "type_text":
				if req.Text == "" || len(req.Text) > 65536 || strings.ContainsRune(req.Text, 0) {
					return errors.New("type_text requires non-empty UTF-8 text without NUL")
				}
			case "key_press":
				if req.Key == "" || len(req.Key) > 64 || strings.ContainsRune(req.Key, 0) {
					return errors.New("key_press requires a valid key name")
				}
			case "hotkey":
				if len(req.Keys) == 0 || len(req.Keys) > 6 {
					return errors.New("hotkey requires 1..6 keys")
				}
			default:
				return fmt.Errorf("unsupported keyboard action %q", req.Action)
			}
			return nil
		})
	case OpGUITouch:
		return decodeGUI(r, false, func(req *GUITouchRequest) error {
			switch req.Action {
			case "tap", "long_press", "swipe":
				if !validCoords(req.X, req.Y, req.ToX, req.ToY) {
					return errors.New("touch coordinates out of bounds")
				}
				if req.DurationMS < 0 || req.DurationMS > 30000 {
					return errors.New("touch duration_ms must be 0..30000")
				}
			case "keyevent":
				if req.KeyCode < 0 || req.KeyCode > 1000 {
					return errors.New("invalid android key_code")
				}
			default:
				return fmt.Errorf("unsupported touch action %q", req.Action)
			}
			return nil
		})
	case OpGUIUITree:
		return decodeGUI(r, true, func(req *GUIUITreeRequest) error {
			if req.MaxDepth < 0 || req.MaxDepth > 64 {
				return errors.New("max_depth must be 0..64")
			}
			return nil
		})
	case OpGUIClipboard:
		return decodeGUI(r, false, func(req *GUIClipboardRequest) error {
			if req.Action != "get" && req.Action != "set" {
				return fmt.Errorf("unsupported clipboard action %q", req.Action)
			}
			return nil
		})
	case OpMobileApp:
		return decodeGUI(r, false, func(req *MobileAppRequest) error {
			switch req.Action {
			case "install":
				if req.APKPath == "" || strings.ContainsAny(req.APKPath, "\x00\n\r;&|") {
					return errors.New("invalid apk_path")
				}
			case "launch", "stop", "uninstall":
				if req.Package == "" || strings.ContainsAny(req.Package, " \t\n\r\x00;&|/") {
					return errors.New("invalid package name")
				}
			default:
				return fmt.Errorf("unsupported mobile_app action %q", req.Action)
			}
			return nil
		})
	case OpMobileSensor:
		return decodeGUI(r, false, func(req *MobileSensorRequest) error {
			switch req.Sensor {
			case "gps":
				if req.Latitude < -90 || req.Latitude > 90 || req.Longitude < -180 || req.Longitude > 180 {
					return errors.New("invalid GPS coordinates")
				}
			case "orientation":
				if !slices.Contains([]int{0, 90, 180, 270}, req.Rotation) {
					return errors.New("orientation rotation must be 0, 90, 180 or 270")
				}
			default:
				return fmt.Errorf("unsupported mobile sensor %q", req.Sensor)
			}
			return nil
		})
	}
	return nil
}
