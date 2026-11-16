package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Moksh-10/agent-sandbox/types"
)

func TestComputerScreenshotClickType(t *testing.T) {
	dir := t.TempDir()
	out, errMsg := RunTool(dir, types.ToolCall{
		Name:      types.ToolComputer,
		Arguments: map[string]string{"action": "screenshot"},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "Browser") || !strings.Contains(out, deskRel) || !strings.Contains(out, "1280x720") {
		t.Fatalf("screenshot output: %s", out)
	}
	png := filepath.Join(dir, deskRel)
	if st, err := os.Stat(png); err != nil || st.Size() < 100 {
		t.Fatalf("png missing or tiny: %v", err)
	}

	out, errMsg = RunTool(dir, types.ToolCall{
		Name:      types.ToolComputer,
		Arguments: map[string]string{"action": "left_click", "coordinate": "120,80"},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "focused: Browser") {
		t.Fatalf("click: %s", out)
	}

	out, errMsg = RunTool(dir, types.ToolCall{
		Name:      types.ToolComputer,
		Arguments: map[string]string{"action": "type", "text": "hello"},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("type: %s", out)
	}
}

func TestComputerScrollAndZoom(t *testing.T) {
	dir := t.TempDir()
	_, errMsg := RunTool(dir, types.ToolCall{
		Name: types.ToolComputer, Arguments: map[string]string{"action": "left_click", "x": "100", "y": "100"},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	out, errMsg := RunTool(dir, types.ToolCall{
		Name: types.ToolComputer,
		Arguments: map[string]string{
			"action": "scroll", "scroll_direction": "down", "scroll_amount": "2",
		},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "scrolled down") {
		t.Fatalf("scroll: %s", out)
	}

	out, errMsg = RunTool(dir, types.ToolCall{
		Name: types.ToolComputer,
		Arguments: map[string]string{
			"action": "zoom", "region": "60,50,400,300",
		},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "zoom region") || !strings.Contains(out, "desktop-zoom") {
		t.Fatalf("zoom: %s", out)
	}
}

func TestComputerCursorPosition(t *testing.T) {
	out, errMsg := RunTool(t.TempDir(), types.ToolCall{
		Name: types.ToolComputer, Arguments: map[string]string{"action": "cursor_position"},
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "cursor_position:") {
		t.Fatal(out)
	}
}

func TestComputerUnknownAction(t *testing.T) {
	_, errMsg := RunTool(t.TempDir(), types.ToolCall{
		Name:      types.ToolComputer,
		Arguments: map[string]string{"action": "fly"},
	})
	if errMsg == "" {
		t.Fatal("want error")
	}
}
