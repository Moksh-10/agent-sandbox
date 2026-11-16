package worker

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Computer use follows the harness pattern used by Anthropic, OpenAI, and Cursor:
//
//   - The model issues structured actions (screenshot / click / type / …).
//   - The environment executes them and returns a screenshot (image) plus a
//     short text description so text-only models still work.
//   - Coordinates are in the pixel space of the screenshot we return
//     (origin top-left). If we ever downscale, we must scale clicks back up.
//   - Actions in one model turn must run in order (a click then a type).
//
// This file is the learning backend: an in-process virtual desktop (no X11 /
// Playwright). A production swap would keep the same action names and wire
// them to xdotool (Anthropic demo), Playwright, or E2B Desktop.

const (
	// Recommended sizes from Anthropic (~WXGA) and OpenAI (1440×900 for browser).
	// Stick to 1280×720 so screenshots stay under typical vision downscale limits.
	deskW = 1280
	deskH = 720

	deskRel      = ".agent/desktop.png"
	deskStateRel = ".agent/desktop.json"
)

type deskWindow struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	W     int    `json:"w"`
	H     int    `json:"h"`
	Body  string `json:"body"`
	Focus bool   `json:"focus"`
}

type desktop struct {
	Width   int          `json:"width"`
	Height  int          `json:"height"`
	CursorX int          `json:"cursor_x"`
	CursorY int          `json:"cursor_y"`
	Windows []deskWindow `json:"windows"`
	Log     []string     `json:"log"`
}

var deskMu sync.Mutex

func computer(workspace string, args map[string]string) (string, error) {
	deskMu.Lock()
	defer deskMu.Unlock()

	d, err := loadDesktop(workspace)
	if err != nil {
		return "", err
	}

	action := normalizeAction(args["action"])
	x, y, hasCoord := parseCoordinate(args, d.CursorX, d.CursorY)

	switch action {
	case "screenshot":
		return observe(workspace, d, "screenshot", false)
	case "cursor_position":
		return fmt.Sprintf("cursor_position: [%d, %d]\ndisplay: %dx%d", d.CursorX, d.CursorY, d.Width, d.Height), nil
	case "wait":
		sec := atoiDef(args["duration"], 1)
		if sec < 0 {
			sec = 0
		}
		if sec > 30 {
			return "", fmt.Errorf("wait duration %d exceeds 30s cap", sec)
		}
		time.Sleep(time.Duration(sec) * time.Second)
		d.note(fmt.Sprintf("wait %ds", sec))
		_ = saveDesktop(workspace, d)
		return observe(workspace, d, "wait", true)
	case "mouse_move", "move":
		if !hasCoord {
			return "", fmt.Errorf("%s requires coordinate (x,y) or x and y", action)
		}
		d.CursorX, d.CursorY = clamp(x, 0, d.Width-1), clamp(y, 0, d.Height-1)
		d.note(fmt.Sprintf("mouse_move → (%d,%d)", d.CursorX, d.CursorY))
	case "left_click", "click":
		if hasCoord {
			d.CursorX, d.CursorY = clamp(x, 0, d.Width-1), clamp(y, 0, d.Height-1)
		}
		focusAt(d, d.CursorX, d.CursorY)
		d.note(fmt.Sprintf("left_click at (%d,%d) → focus=%s", d.CursorX, d.CursorY, focusedTitle(d)))
	case "right_click":
		if hasCoord {
			d.CursorX, d.CursorY = clamp(x, 0, d.Width-1), clamp(y, 0, d.Height-1)
		}
		focusAt(d, d.CursorX, d.CursorY)
		d.note(fmt.Sprintf("right_click at (%d,%d) → focus=%s", d.CursorX, d.CursorY, focusedTitle(d)))
	case "double_click":
		if hasCoord {
			d.CursorX, d.CursorY = clamp(x, 0, d.Width-1), clamp(y, 0, d.Height-1)
		}
		focusAt(d, d.CursorX, d.CursorY)
		d.note(fmt.Sprintf("double_click at (%d,%d) → focus=%s", d.CursorX, d.CursorY, focusedTitle(d)))
	case "left_click_drag", "drag":
		sx, sy, ok := parseNamedCoordinate(args, "start_x", "start_y", "start_coordinate")
		if !ok || !hasCoord {
			return "", fmt.Errorf("left_click_drag requires start_coordinate (or start_x/start_y) and coordinate (or x/y)")
		}
		d.CursorX, d.CursorY = clamp(sx, 0, d.Width-1), clamp(sy, 0, d.Height-1)
		focusAt(d, d.CursorX, d.CursorY)
		d.CursorX, d.CursorY = clamp(x, 0, d.Width-1), clamp(y, 0, d.Height-1)
		d.note(fmt.Sprintf("left_click_drag (%d,%d)→(%d,%d)", sx, sy, d.CursorX, d.CursorY))
	case "type":
		text := args["text"]
		if text == "" {
			return "", fmt.Errorf("type requires text")
		}
		w := focused(d)
		if w == nil {
			return "", fmt.Errorf("nothing focused; left_click a window first")
		}
		w.Body += text
		d.note(fmt.Sprintf("type %q into %s", truncateRunes(text, 40), w.Title))
	case "key":
		key := args["text"]
		if key == "" {
			return "", fmt.Errorf("key requires text (key name or combo, e.g. Return, ctrl+s)")
		}
		w := focused(d)
		if w == nil {
			return "", fmt.Errorf("nothing focused; left_click a window first")
		}
		applyKey(w, d, key)
	case "scroll":
		if hasCoord {
			d.CursorX, d.CursorY = clamp(x, 0, d.Width-1), clamp(y, 0, d.Height-1)
		}
		dir := strings.ToLower(strings.TrimSpace(args["scroll_direction"]))
		if dir == "" {
			if dy := atoiDef(args["scroll_y"], 0); dy < 0 {
				dir = "up"
			} else {
				dir = "down"
			}
		}
		amount := atoiDef(args["scroll_amount"], 3)
		if amount < 1 {
			amount = 1
		}
		if amount > 100 {
			return "", fmt.Errorf("scroll_amount %d too large (max 100)", amount)
		}
		w := focused(d)
		if w != nil {
			w.Body = fmt.Sprintf("[scrolled %s ×%d]\n%s", dir, amount, w.Body)
		}
		d.note(fmt.Sprintf("scroll %s×%d at (%d,%d)", dir, amount, d.CursorX, d.CursorY))
	case "zoom":
		// Crop a region of the virtual desktop (Anthropic zoom), still reporting
		// coordinates in full-screenshot space.
		x0, y0, x1, y1, ok := parseRegion(args, d)
		if !ok {
			return "", fmt.Errorf("zoom requires region as x0,y0,x1,y1 (or x0/y0/x1/y1)")
		}
		path, desc, b64, err := renderRegion(workspace, d, x0, y0, x1, y1)
		if err != nil {
			return "", err
		}
		return formatObservation("zoom", path, desc, b64, d, true), nil
	default:
		return "", fmt.Errorf("unknown action %q; want screenshot|cursor_position|wait|mouse_move|left_click|right_click|double_click|left_click_drag|type|key|scroll|zoom", action)
	}

	if err := saveDesktop(workspace, d); err != nil {
		return "", err
	}
	// After each mutating action, return a fresh screenshot (OpenAI/Anthropic:
	// the model should see the outcome without an extra round trip).
	return observe(workspace, d, action, true)
}

func normalizeAction(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "click":
		return "left_click"
	case "move":
		return "mouse_move"
	case "drag":
		return "left_click_drag"
	default:
		return s
	}
}

func applyKey(w *deskWindow, d *desktop, key string) {
	low := strings.ToLower(key)
	switch {
	case low == "return" || low == "enter":
		w.Body += "\n"
	case low == "tab":
		w.Body += "\t"
	case low == "backspace":
		if r := []rune(w.Body); len(r) > 0 {
			w.Body = string(r[:len(r)-1])
		}
	case low == "escape":
		d.note("escape")
	case strings.Contains(low, "+"):
		// Modifier combos (ctrl+s): record only; virtual desktop has no OS apps.
		d.note("key " + key)
	default:
		w.Body += key
	}
	if !strings.Contains(low, "+") && low != "escape" {
		d.note(fmt.Sprintf("key %q in %s", key, w.Title))
	}
}

func observe(workspace string, d *desktop, action string, includeImage bool) (string, error) {
	path, desc, b64, err := renderDesktop(workspace, d)
	if err != nil {
		return "", err
	}
	return formatObservation(action, path, desc, b64, d, includeImage), nil
}

func formatObservation(action, path, desc, b64 string, d *desktop, includeImage bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ok action=%s\n", action)
	fmt.Fprintf(&b, "display: %dx%d\n", d.Width, d.Height)
	fmt.Fprintf(&b, "screenshot: %s\n", path)
	fmt.Fprintf(&b, "cursor: [%d, %d]\n", d.CursorX, d.CursorY)
	b.WriteString(desc)
	if includeImage && b64 != "" {
		// Full PNG on disk; include a short base64 prefix so vision-capable
		// harnesses can detect an image was produced. Loading the whole image
		// into the text context would blow the token budget.
		fmt.Fprintf(&b, "\nimage_media_type: image/png\nimage_path: %s\nimage_bytes: %d\n", path, len(b64)*3/4)
		fmt.Fprintf(&b, "image_base64_sha_hint: %s… (%d chars total; read the PNG file or enable vision to view)\n", truncateRunes(b64, 48), len(b64))
	}
	return b.String()
}

func defaultDesktop() *desktop {
	return &desktop{
		Width: deskW, Height: deskH,
		CursorX: deskW / 2, CursorY: deskH / 2,
		Windows: []deskWindow{
			{ID: "browser", Title: "Browser — about:blank", X: 60, Y: 50, W: 720, H: 420, Body: "Address: about:blank\n\n(empty page)", Focus: true},
			{ID: "terminal", Title: "Terminal", X: 420, Y: 280, W: 720, H: 360, Body: "$ ", Focus: false},
		},
	}
}

func loadDesktop(workspace string) (*desktop, error) {
	path := filepath.Join(workspace, deskStateRel)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			d := defaultDesktop()
			_ = saveDesktop(workspace, d)
			return d, nil
		}
		return nil, err
	}
	var d desktop
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("desktop state corrupt: %w", err)
	}
	if d.Width == 0 {
		d.Width = deskW
	}
	if d.Height == 0 {
		d.Height = deskH
	}
	if len(d.Windows) == 0 {
		return defaultDesktop(), nil
	}
	return &d, nil
}

func saveDesktop(workspace string, d *desktop) error {
	if err := os.MkdirAll(filepath.Join(workspace, ".agent"), 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(workspace, deskStateRel), b, 0o640)
}

func (d *desktop) note(s string) {
	d.Log = append(d.Log, s)
	if len(d.Log) > 20 {
		d.Log = d.Log[len(d.Log)-20:]
	}
}

func focused(d *desktop) *deskWindow {
	for i := range d.Windows {
		if d.Windows[i].Focus {
			return &d.Windows[i]
		}
	}
	return nil
}

func focusedTitle(d *desktop) string {
	if w := focused(d); w != nil {
		return w.Title
	}
	return "(none)"
}

func focusAt(d *desktop, x, y int) {
	for i := range d.Windows {
		d.Windows[i].Focus = false
	}
	for i := len(d.Windows) - 1; i >= 0; i-- {
		w := &d.Windows[i]
		if x >= w.X && x < w.X+w.W && y >= w.Y && y < w.Y+w.H {
			w.Focus = true
			return
		}
	}
}

func renderDesktop(workspace string, d *desktop) (relPath, desc, b64 string, err error) {
	img := image.NewRGBA(image.Rect(0, 0, d.Width, d.Height))
	fill(img, color.RGBA{R: 0x2b, G: 0x2d, B: 0x3a, A: 0xff})
	for y := d.Height - 32; y < d.Height; y++ {
		for x := 0; x < d.Width; x++ {
			img.Set(x, y, color.RGBA{R: 0x1a, G: 0x1c, B: 0x26, A: 0xff})
		}
	}
	for _, w := range d.Windows {
		drawWindow(img, w)
	}
	drawCursor(img, d.CursorX, d.CursorY, d.Width, d.Height)
	return writePNG(workspace, deskRel, img, describeDesktop(d))
}

func renderRegion(workspace string, d *desktop, x0, y0, x1, y1 int) (relPath, desc, b64 string, err error) {
	if x1 <= x0 || y1 <= y0 {
		return "", "", "", fmt.Errorf("invalid zoom region")
	}
	full := image.NewRGBA(image.Rect(0, 0, d.Width, d.Height))
	fill(full, color.RGBA{R: 0x2b, G: 0x2d, B: 0x3a, A: 0xff})
	for _, w := range d.Windows {
		drawWindow(full, w)
	}
	drawCursor(full, d.CursorX, d.CursorY, d.Width, d.Height)
	crop := image.NewRGBA(image.Rect(0, 0, x1-x0, y1-y0))
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			crop.Set(x-x0, y-y0, full.At(x, y))
		}
	}
	rel := fmt.Sprintf(".agent/desktop-zoom-%d-%d-%d-%d.png", x0, y0, x1, y1)
	desc = fmt.Sprintf("zoom region: [%d,%d]–[%d,%d] (coordinates still refer to the full %dx%d display)\n%s", x0, y0, x1, y1, d.Width, d.Height, describeDesktop(d))
	return writePNG(workspace, rel, crop, desc)
}

func writePNG(workspace, rel string, img image.Image, desc string) (string, string, string, error) {
	if err := os.MkdirAll(filepath.Join(workspace, ".agent"), 0o750); err != nil {
		return "", "", "", err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(filepath.Join(workspace, rel), buf.Bytes(), 0o640); err != nil {
		return "", "", "", err
	}
	return rel, desc, base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func describeDesktop(d *desktop) string {
	var b strings.Builder
	fmt.Fprintf(&b, "focused: %s\nwindows:\n", focusedTitle(d))
	for _, w := range d.Windows {
		mark := " "
		if w.Focus {
			mark = "*"
		}
		fmt.Fprintf(&b, "  %s %s at (%d,%d) %dx%d\n", mark, w.Title, w.X, w.Y, w.W, w.H)
		fmt.Fprintf(&b, "      body: %s\n", truncateRunes(strings.ReplaceAll(w.Body, "\n", " / "), 100))
	}
	if len(d.Log) > 0 {
		b.WriteString("recent:\n")
		start := 0
		if len(d.Log) > 5 {
			start = len(d.Log) - 5
		}
		for _, line := range d.Log[start:] {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
	}
	return b.String()
}

func drawWindow(img *image.RGBA, w deskWindow) {
	bg := color.RGBA{R: 0xee, G: 0xef, B: 0xf2, A: 0xff}
	title := color.RGBA{R: 0x4a, G: 0x6f, B: 0xa5, A: 0xff}
	if w.Focus {
		title = color.RGBA{R: 0x3d, G: 0x8b, B: 0xd4, A: 0xff}
	}
	b := img.Bounds()
	for y := w.Y; y < w.Y+w.H && y < b.Max.Y; y++ {
		for x := w.X; x < w.X+w.W && x < b.Max.X; x++ {
			if x < 0 || y < 0 {
				continue
			}
			if y < w.Y+24 {
				img.Set(x, y, title)
			} else {
				img.Set(x, y, bg)
			}
		}
	}
}

func drawCursor(img *image.RGBA, cx, cy, maxW, maxH int) {
	c := color.RGBA{R: 0xff, G: 0x55, B: 0x55, A: 0xff}
	for dx := -8; dx <= 8; dx++ {
		x, y := cx+dx, cy
		if x >= 0 && x < maxW && y >= 0 && y < maxH {
			img.Set(x, y, c)
		}
		x, y = cx, cy+dx
		if x >= 0 && x < maxW && y >= 0 && y < maxH {
			img.Set(x, y, c)
		}
	}
}

func fill(img *image.RGBA, c color.Color) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			img.Set(x, y, c)
		}
	}
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func atoiDef(s string, def int) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// parseCoordinate accepts Anthropic-style "x,y" / "coordinate", or separate x/y.
func parseCoordinate(args map[string]string, defX, defY int) (x, y int, ok bool) {
	if c := strings.TrimSpace(args["coordinate"]); c != "" {
		parts := strings.Split(c, ",")
		if len(parts) == 2 {
			return atoiDef(parts[0], defX), atoiDef(parts[1], defY), true
		}
	}
	_, hasX := args["x"]
	_, hasY := args["y"]
	if hasX || hasY {
		return atoiDef(args["x"], defX), atoiDef(args["y"], defY), true
	}
	return defX, defY, false
}

func parseNamedCoordinate(args map[string]string, xKey, yKey, pairKey string) (x, y int, ok bool) {
	if c := strings.TrimSpace(args[pairKey]); c != "" {
		parts := strings.Split(c, ",")
		if len(parts) == 2 {
			return atoiDef(parts[0], 0), atoiDef(parts[1], 0), true
		}
	}
	if _, hx := args[xKey]; hx {
		return atoiDef(args[xKey], 0), atoiDef(args[yKey], 0), true
	}
	return 0, 0, false
}

func parseRegion(args map[string]string, d *desktop) (x0, y0, x1, y1 int, ok bool) {
	if r := strings.TrimSpace(args["region"]); r != "" {
		parts := strings.Split(r, ",")
		if len(parts) == 4 {
			x0, y0 = atoiDef(parts[0], 0), atoiDef(parts[1], 0)
			x1, y1 = atoiDef(parts[2], 0), atoiDef(parts[3], 0)
			return clamp(x0, 0, d.Width), clamp(y0, 0, d.Height), clamp(x1, 0, d.Width), clamp(y1, 0, d.Height), true
		}
	}
	if _, h := args["x0"]; h {
		x0, y0 = atoiDef(args["x0"], 0), atoiDef(args["y0"], 0)
		x1, y1 = atoiDef(args["x1"], 0), atoiDef(args["y1"], 0)
		return clamp(x0, 0, d.Width), clamp(y0, 0, d.Height), clamp(x1, 0, d.Width), clamp(y1, 0, d.Height), true
	}
	return 0, 0, 0, 0, false
}
