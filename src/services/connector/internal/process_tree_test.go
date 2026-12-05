package internal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTerminateTreeTaskkillOrderingAndFallback(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}
	slept := time.Duration(0)
	killCalls := 0
	terminateTreeTaskkill(42, 1500*time.Millisecond, run, func(d time.Duration) { slept = d }, func() error {
		killCalls++
		return nil
	})
	if len(calls) != 2 {
		t.Fatalf("taskkill calls = %v, want graceful + forced", calls)
	}
	if strings.Join(calls[0], " ") != "/T /PID 42" {
		t.Fatalf("first call = %v, want graceful tree termination", calls[0])
	}
	if strings.Join(calls[1], " ") != "/T /F /PID 42" {
		t.Fatalf("second call = %v, want forced tree termination", calls[1])
	}
	if slept != 1500*time.Millisecond {
		t.Fatalf("slept %v, want the requested grace", slept)
	}
	if killCalls != 1 {
		t.Fatalf("Kill calls = %d, want 1 last-resort call", killCalls)
	}
}

func TestTerminateTreeTaskkillCapsGrace(t *testing.T) {
	slept := time.Duration(0)
	terminateTreeTaskkill(7, time.Hour, func(context.Context, ...string) error { return nil }, func(d time.Duration) { slept = d }, nil)
	if slept != processTreeMaxGrace {
		t.Fatalf("slept %v, want the %v cap", slept, processTreeMaxGrace)
	}
}

func TestTerminateTreeTaskkillContinuesAfterErrors(t *testing.T) {
	var calls int
	killCalls := 0
	run := func(context.Context, ...string) error {
		calls++
		return errors.New("taskkill not found")
	}
	terminateTreeTaskkill(9, 10*time.Millisecond, run, func(time.Duration) {}, func() error {
		killCalls++
		return errors.New("already exited")
	})
	if calls != 2 || killCalls != 1 {
		t.Fatalf("calls=%d kill=%d, want fallback after both taskkill attempts fail", calls, killCalls)
	}
}

func TestTerminateTreeTaskkillIgnoresInvalidPID(t *testing.T) {
	called := false
	terminateTreeTaskkill(0, time.Second, func(context.Context, ...string) error {
		called = true
		return nil
	}, func(time.Duration) { called = true }, func() error { called = true; return nil })
	if called {
		t.Fatal("invalid pid must not run any termination step")
	}
}
