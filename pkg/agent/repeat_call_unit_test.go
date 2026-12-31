package agent

import (
	"context"
	"errors"
	"testing"
)

func TestNoteRepeatCall_ExactRepeatTripsAtLimit(t *testing.T) {
	tracker := &TurnUsageTracker{}
	fresh := func() map[string]any { return map[string]any{"result": "done"} }
	if noteRepeatCall(tracker, "run_command", nil, fresh(), nil, 3) {
		t.Fatal("first call: unexpected annotation")
	}
	res := fresh()
	if !noteRepeatCall(tracker, "run_command", nil, res, nil, 3) {
		t.Fatal("second call: expected the neutral note")
	}
	if res["note"] != "this call gave the same result 2 times in a row" {
		t.Fatalf("note = %v", res["note"])
	}
	if noteRepeatCall(tracker, "run_command", nil, fresh(), nil, 3) {
		t.Fatal("third (tripping) call: unexpected annotation")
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
	// Fresh map per call, as production always gets: a reused map would
	// carry the note into the next signature and reset the streak.
	fresh := func() map[string]any { return map[string]any{"result": "done"} }
	// Limit 4: note threshold is 2.
	if noteRepeatCall(tracker, "t", nil, fresh(), nil, 4) {
		t.Fatal("first call: unexpected annotation")
	}
	res := fresh()
	if !noteRepeatCall(tracker, "t", nil, res, nil, 4) {
		t.Fatal("second call: expected the neutral note")
	}
	if res["note"] != "this call gave the same result 2 times in a row" {
		t.Fatalf("note = %v", res["note"])
	}
	if res["result"] != "done" {
		t.Fatalf("annotation dropped the original result: %v", res)
	}
	// No second note at 3, and the streak must still be 3 (not reset by
	// the note added to the previous call's map).
	if noteRepeatCall(tracker, "t", nil, fresh(), nil, 4) {
		t.Fatal("third call: unexpected second note")
	}
	if tracker.RepeatCount != 3 {
		t.Fatalf("RepeatCount = %d, want 3 (streak must survive the note)", tracker.RepeatCount)
	}
}

func TestNoteRepeatCall_FailingCallGetsNoNote(t *testing.T) {
	tracker := &TurnUsageTracker{}
	errDisk := errors.New("disk full")
	for i := 0; i < 3; i++ {
		if noteRepeatCall(tracker, "t", nil, nil, errDisk, 6) {
			t.Fatal("failed call must never be annotated")
		}
	}
	if tracker.RepeatCount != 3 {
		t.Fatalf("RepeatCount = %d, want 3 (failures still count toward the streak)", tracker.RepeatCount)
	}
}

func TestNoteRepeatCall_ChangedResultResets(t *testing.T) {
	tracker := &TurnUsageTracker{}
	_ = noteRepeatCall(tracker, "t", nil, map[string]any{"result": "1"}, nil, 3)
	_ = noteRepeatCall(tracker, "t", nil, map[string]any{"result": "1"}, nil, 3)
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
		if noteRepeatCall(tracker, "t", nil, res, nil, 0) {
			t.Fatal("limit 0: unexpected annotation")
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
	if _, err := (&AgentSDK{}).CancelTurn(context.Background(), nil); err == nil {
		t.Fatal("nil request should error")
	}
}
