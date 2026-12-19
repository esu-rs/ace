package ui

import (
	"reflect"
	"testing"

	"gioui.org/layout"
	"gioui.org/op"
)

func sameMap(a, b map[string]any) bool {
	return reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

func TestPanelComputedEnvIsReusedUntilStateOrExpressionsChange(t *testing.T) {
	rt := newPanelRuntime(map[string]any{"x": 1.0, "picked": map[string]bool{"a": true}, "tags": []any{"a"}}, nil)
	computed := map[string]string{"y": "x * 2"}

	env, err := rt.computedEnv(computed)
	if err != nil || env["y"] != 2.0 {
		t.Fatalf("unexpected env %v, %v", env, err)
	}
	if again, _ := rt.computedEnv(map[string]string{"y": "x * 2"}); !sameMap(env, again) {
		t.Fatal("an unchanged panel must reuse its environment")
	}

	rt.state["x"] = 3.0
	env, _ = rt.computedEnv(computed)
	if env["y"] != 6.0 {
		t.Fatalf("a state change must re-evaluate, got y=%v", env["y"])
	}
	if env, _ = rt.computedEnv(map[string]string{"y": "x * 3"}); env["y"] != 9.0 {
		t.Fatalf("an expression change must re-evaluate, got y=%v", env["y"])
	}

	// In-place changes to nested state are seen too.
	prev := env
	rt.state["picked"].(map[string]bool)["b"] = true
	if env, _ = rt.computedEnv(map[string]string{"y": "x * 3"}); sameMap(prev, env) {
		t.Fatal("changing a map in state must re-evaluate")
	}
	prev = env
	rt.state["tags"] = []any{"a", "b"}
	if env, _ = rt.computedEnv(map[string]string{"y": "x * 3"}); sameMap(prev, env) {
		t.Fatal("changing a list in state must re-evaluate")
	}

	// A control that changes state rewrites the environment in place for the
	// rest of the frame and makes the next frame evaluate afresh.
	rt.computed = map[string]string{"y": "x * 3"}
	rt.state["x"] = 4.0
	var ops op.Ops
	rt.notifyStateChanged(layout.Context{Ops: &ops}, env)
	if env["y"] != 12.0 {
		t.Fatalf("notifyStateChanged must refresh the frame's environment, got y=%v", env["y"])
	}
	rt.state["x"] = 3.0 // back to the state the environment was first computed for
	if next, _ := rt.computedEnv(map[string]string{"y": "x * 3"}); sameMap(env, next) || next["y"] != 9.0 {
		t.Fatalf("the environment rewritten by notifyStateChanged must not be reused, got y=%v", next["y"])
	}
}

func TestSameStateValueTreatsNilAndEmptyAlike(t *testing.T) {
	for _, tc := range []struct {
		a, b any
		want bool
	}{
		{[]string(nil), []string{}, true},
		{map[string]bool(nil), map[string]bool{}, true},
		{map[string]any(nil), map[string]any{}, true},
		{[]any{map[string]any{"k": []float64{1}}}, []any{map[string]any{"k": []float64{1}}}, true},
		{[]any{map[string]any{"k": []float64{1}}}, []any{map[string]any{"k": []float64{2}}}, false},
		{[]string{"a"}, []any{"a"}, false},
		{1.0, 1.0, true},
		{"a", "b", false},
	} {
		if got := sameStateValue(tc.a, tc.b); got != tc.want {
			t.Errorf("sameStateValue(%#v, %#v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
