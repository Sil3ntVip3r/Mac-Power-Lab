package priority

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"reflect"
	"testing"
	"time"
)

func TestValidateNiceBounds(t *testing.T) {
	for _, value := range []int{MinimumNice, 0, MaximumNice} {
		if err := ValidateNice(value); err != nil {
			t.Fatalf("value %d: %v", value, err)
		}
	}
	for _, value := range []int{MinimumNice - 1, MaximumNice + 1} {
		if err := ValidateNice(value); err == nil {
			t.Fatalf("value %d unexpectedly accepted", value)
		}
	}
}

func TestNormalizedChildLaunchOrdering(t *testing.T) {
	var order []string
	set := func(_ context.Context, value int) error {
		order = append(order, "set:"+string(rune('0'+value)))
		return nil
	}
	start := func(context.Context, string, ...string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
		order = append(order, "start")
		return nil, nil, nil, nil
	}
	if _, _, _, err := startNormalizedWith(context.Background(), 5, "workload", nil, set, start); err != nil {
		t.Fatal(err)
	}
	if want := []string{"set:0", "start", "set:5"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order=%v want=%v", order, want)
	}
}

func TestNormalizedChildStartTimePrecedesDelayedRestoration(t *testing.T) {
	current := time.Unix(1_000, 0)
	startedAt := current.Add(time.Second)
	setCalls := 0
	set := func(_ context.Context, _ int) error {
		setCalls++
		if setCalls == 2 {
			current = current.Add(5 * time.Second)
		}
		return nil
	}
	start := func(context.Context, string, ...string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
		current = startedAt
		return nil, nil, nil, nil
	}

	_, _, _, got, err := startNormalizedAtWith(
		context.Background(),
		5,
		"workload",
		nil,
		set,
		start,
		func() time.Time { return current },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(startedAt) {
		t.Fatalf("startedAt=%s want child start %s", got, startedAt)
	}
	if !current.Equal(startedAt.Add(5 * time.Second)) {
		t.Fatalf("delayed restoration did not run: current=%s", current)
	}
}

func TestNormalizedChildRestoreFailureIsFatal(t *testing.T) {
	calls := 0
	set := func(context.Context, int) error {
		calls++
		if calls == 2 {
			return errors.New("restore failed")
		}
		return nil
	}
	start := func(context.Context, string, ...string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
		return nil, nil, nil, nil
	}
	if _, _, _, err := startNormalizedWith(context.Background(), 10, "workload", nil, set, start); err == nil {
		t.Fatal("expected restore failure")
	}
}

func TestZeroPriorityStartsWithoutProcessTransition(t *testing.T) {
	set := func(context.Context, int) error {
		t.Fatal("zero-priority child must not change the parent")
		return nil
	}
	started := false
	start := func(context.Context, string, ...string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
		started = true
		return nil, nil, nil, nil
	}
	if _, _, _, err := startNormalizedWith(context.Background(), 0, "workload", nil, set, start); err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Fatal("child was not started")
	}
}

func TestForPIDRejectsNonPositivePID(t *testing.T) {
	if _, err := ForPID(0); err == nil {
		t.Fatal("expected PID validation error")
	}
}
