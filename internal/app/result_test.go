package app

import "testing"

func TestBusinessFailureOverridesSucceededState(t *testing.T) {
	refused := operationItem{State: "succeeded", Result: map[string]any{"ok": false, "error": "积分不足"}}
	if failed, code, detail := businessFailure(refused); !failed || code != "operation_failed" || detail != "积分不足" {
		t.Fatalf("got %v %q %q", failed, code, detail)
	}
	for _, op := range []operationItem{
		{State: "succeeded", Result: map[string]any{"ok": true}},
		{State: "succeeded", Result: map[string]any{"key": "points_name"}},
		{State: "succeeded"},
		{State: "pending", Result: map[string]any{"ok": false}},
	} {
		if failed, _, _ := businessFailure(op); failed {
			t.Fatalf("unexpected failure: %+v", op)
		}
	}
}
