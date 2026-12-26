package socket

import "testing"

// BroadcastJSONWhere reaches only the sessions keep accepts (exec output, APL-1232).
func TestBroadcastJSONWhere(t *testing.T) {
	h := NewAdminHub()
	mk := func(id, role string) *AdminSession {
		s := &AdminSession{ID: id, Role: role, Send: make(chan []byte, 4), done: make(chan struct{})}
		if err := h.Register(s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	editor, viewer := mk("a", "editor"), mk("b", "viewer")
	h.BroadcastJSONWhere(map[string]any{"type": "exec_output"}, func(s *AdminSession) bool { return s.Role == "editor" })
	if len(editor.Send) != 1 || len(viewer.Send) != 0 {
		t.Errorf("editor got %d, viewer got %d", len(editor.Send), len(viewer.Send))
	}
	if !editor.SendJSON(map[string]any{"type": "x"}) || len(editor.Send) != 2 {
		t.Error("SendJSON did not queue")
	}
	close(viewer.done)
	if viewer.SendJSON(map[string]any{"type": "x"}) {
		t.Error("SendJSON queued to a closing session")
	}
}
