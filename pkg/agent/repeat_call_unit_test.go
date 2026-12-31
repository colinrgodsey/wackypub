package agent

import (
	"context"
	"errors"
	"testing"
)

func TestNoteRepeatCall_ExactRepeatTripsAtLimit(t *testing.T) {
	tracker := &TurnUsageTracker{}
	res := map[string]any{"result": "done"}
	if out := noteRepeatCall(tracker, "test_tool.sh", nil, res, nil, 3); out != nil {
		t.Fatalf("first call: expected no annotation, got %v", out)
	}
	if out := noteRepeatCall(tracker, "test_tool.sh", nil, res, nil, 3); out == nil || out["note"] != "this call gave the same result 2 times in a row" {
		t.Fatalf("second call: expected the neutral note, got %v", out)
	}
	if out := noteRepeatCall(tracker, "test_tool.sh", nil, res, nil, 3); out != nil {
		t.Fatalf("third (tripping) call: expected no annotation, got %v", out)
	}
	if !tracker.RepeatTripped {
		t.Fatal("expected RepeatTripped after 3 identical calls with limit 3")
	}
	if tracker.RepeatCount != 3 {
		t.Fatalf("RepeatCount = %d, want 3", tracker.RepeatCount)
	}
}

func TestNoteRepeatCall_NoteAtThreshold(t *testing.T) {
	tracker := &TurnUsageTracker{}
	res := map[string]any{"result": "done"}
	// Limit 4: note threshold is 2.
	if out := noteRepeatCall(tracker, "t", nil, res, nil, 4); out != nil {
		t.Fatalf("first call: unexpected annotation %v", out)
	}
	out := noteRepeatCall(tracker, "t", nil, res, nil, 4)
	if out == nil || out["note"] != "this call gave the same result 2 times in a row" {
		t.Fatalf("second call: expected the neutral note, got %v", out)
	}
	if out["result"] != "done" {
		t.Fatalf("annotation dropped the original result: %v", out)
	}
	// No second note at 3.
	if out := noteRepeatCall(tracker, "t", nil, res, nil, 4); out != nil {
		t.Fatalf("third call: unexpected second note %v", out)
	}
}

func TestNoteRepeatCall_ChangedResultResets(t *testing.T) {
	tracker := &TurnUsageTracker{}
	_ = noteRepeatCall(tracker, "t", nil, map[string]any{"result": "1"}, nil, 3)
	_ = noteRepeatCall(tracker, "t", nil, map[string]any{"result": "1"}, nil, 3)
	// Different result resets the streak (polling case).
	_ = noteRepeatCall(tracker, "t", nil, map[string]any{"result": "2"}, nil, 3)
	if tracker.RepeatCount != 1 {
		t.Fatalf("RepeatCount = %d, want 1 after a changed result", tracker.RepeatCount)
	}
	if tracker.RepeatTripped {
		t.Fatal("changed result must not trip")
	}
}

func TestNoteRepeatCall_DifferentArgsReset(t *testing.T) {
	tracker := &TurnUsageTracker{}
	res := map[string]any{"result": "done"}
	_ = noteRepeatCall(tracker, "t", map[string]any{"arg": "a"}, res, nil, 3)
	_ = noteRepeatCall(tracker, "t", map[string]any{"arg": "b"}, res, nil, 3)
	if tracker.RepeatCount != 1 {
		t.Fatalf("RepeatCount = %d, want 1 after different arguments", tracker.RepeatCount)
	}
}

func TestNoteRepeatCall_ErrorTextIsPartOfSignature(t *testing.T) {
	tracker := &TurnUsageTracker{}
	errA := errors.New("boom")
	errB := errors.New("different")
	_ = noteRepeatCall(tracker, "t", nil, nil, errA, 3)
	_ = noteRepeatCall(tracker, "t", nil, nil, errB, 3)
	if tracker.RepeatCount != 1 {
		t.Fatalf("RepeatCount = %d, want 1 after a different error", tracker.RepeatCount)
	}
}

func TestNoteRepeatCall_LimitZeroDisables(t *testing.T) {
	tracker := &TurnUsageTracker{}
	res := map[string]any{"result": "done"}
	for i := 0; i < 10; i++ {
		if out := noteRepeatCall(tracker, "t", nil, res, nil, 0); out != nil {
			t.Fatalf("limit 0: unexpected annotation %v", out)
		}
	}
	if tracker.RepeatTripped {
		t.Fatal("limit 0 must never trip")
	}
}

func TestEffectiveRepeatCallLimit(t *testing.T) {
	if got := effectiveRepeatCallLimit(nil); got != DefaultRepeatCallLimit {
		t.Fatalf("nil config: got %d, want default %d", got, DefaultRepeatCallLimit)
	}
	if got := effectiveRepeatCallLimit(&RuntimeConfig{}); got != DefaultRepeatCallLimit {
		t.Fatalf("unset: got %d, want default %d", got, DefaultRepeatCallLimit)
	}
	zero := 0
	if got := effectiveRepeatCallLimit(&RuntimeConfig{RepeatCallLimit: &zero}); got != 0 {
		t.Fatalf("explicit 0: got %d, want 0 (disabled)", got)
	}
	five := 5
	if got := effectiveRepeatCallLimit(&RuntimeConfig{RepeatCallLimit: &five}); got != 5 {
		t.Fatalf("explicit 5: got %d, want 5", got)
	}
	// The tracker must start untripped on a fresh turn.
	if _, err := (&AgentSDK{}).CancelTurn(context.Background(), nil); err == nil {
		t.Fatal("nil request should error")
	}
}
