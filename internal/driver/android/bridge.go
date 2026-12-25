package android

import (
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/rpc"
)

var (
	boundsRe = regexp.MustCompile(`^\[(\d+),(\d+)\]\[(\d+),(\d+)\]$`)
	pkgRe    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*)+$`)
)

func FormatTouchArgs(req rpc.GUITouchRequest) ([]string, error) {
	i := strconv.Itoa
	switch req.Action {
	case "tap":
		return []string{"input", "tap", i(req.X), i(req.Y)}, nil
	case "long_press":
		return []string{"input", "swipe", i(req.X), i(req.Y), i(req.X), i(req.Y), i(cmp.Or(req.DurationMS, 600))}, nil
	case "swipe":
		return []string{"input", "swipe", i(req.X), i(req.Y), i(req.ToX), i(req.ToY), i(cmp.Or(req.DurationMS, 300))}, nil
	case "keyevent":
		return []string{"input", "keyevent", i(req.KeyCode)}, nil
	default:
		return nil, fmt.Errorf("unsupported android touch action %q", req.Action)
	}
}

func ValidatePackageName(pkg string) error {
	if !pkgRe.MatchString(pkg) {
		return fmt.Errorf("invalid android package name %q", pkg)
	}
	return nil
}

func FormatSensorArgs(req rpc.MobileSensorRequest) ([]string, error) {
	switch req.Sensor {
	case "gps":
		return []string{"setprop", "persist.basalt.gps.location", fmt.Sprintf("%.6f,%.6f,%.2f", req.Latitude, req.Longitude, req.Altitude)}, nil
	case "orientation":
		return []string{"settings", "put", "system", "user_rotation", strconv.Itoa(req.Rotation / 90)}, nil
	default:
		return nil, fmt.Errorf("unsupported android sensor %q", req.Sensor)
	}
}

type xmlHierarchy struct {
	XMLName xml.Name  `xml:"hierarchy"`
	Nodes   []xmlNode `xml:"node"`
}

type xmlNode struct {
	Class       string    `xml:"class,attr"`
	Text        string    `xml:"text,attr"`
	ContentDesc string    `xml:"content-desc,attr"`
	ResourceID  string    `xml:"resource-id,attr"`
	Bounds      string    `xml:"bounds,attr"`
	Clickable   string    `xml:"clickable,attr"`
	Focused     string    `xml:"focused,attr"`
	Children    []xmlNode `xml:"node"`
}

func parseBounds(raw string) rpc.Rect {
	m := boundsRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) != 5 {
		return rpc.Rect{}
	}
	x1, _ := strconv.Atoi(m[1])
	y1, _ := strconv.Atoi(m[2])
	x2, _ := strconv.Atoi(m[3])
	y2, _ := strconv.Atoi(m[4])
	return rpc.Rect{X: x1, Y: y1, Width: max(0, x2-x1), Height: max(0, y2-y1)}
}

func convertNode(n xmlNode, depth, maxDepth int) rpc.UINode {
	out := rpc.UINode{
		Role: n.Class, Name: cmp.Or(n.Text, n.ContentDesc, n.ResourceID),
		Value: n.Text, Bounds: parseBounds(n.Bounds),
		Clickable: n.Clickable == "true", Focused: n.Focused == "true",
	}
	if maxDepth <= 0 || depth < maxDepth {
		for _, c := range n.Children {
			out.Children = append(out.Children, convertNode(c, depth+1, maxDepth))
		}
	}
	return out
}

func ParseUIAutomatorXML(raw []byte, maxDepth int) (*rpc.UINode, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty uiautomator XML")
	}
	var h xmlHierarchy
	if err := xml.Unmarshal(raw, &h); err != nil {
		return nil, fmt.Errorf("parse uiautomator xml: %w", err)
	}
	root := &rpc.UINode{Role: "android.hierarchy", Name: "Android"}
	for _, n := range h.Nodes {
		root.Children = append(root.Children, convertNode(n, 1, maxDepth))
	}
	return root, nil
}
