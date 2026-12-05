package usdm

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSnapshotFIFOReleasesCanceledHeadWithoutSpendingWeight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := newSnapshotBudget()
		started := time.Now()
		budget.backoff(started.Add(time.Hour))
		head, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		go func() { first <- budget.Wait(head) }()
		synctest.Wait()
		order := make(chan int, 2)
		for _, id := range []int{2, 3} {
			go func() {
				if err := budget.Wait(t.Context()); err != nil {
					t.Error(err)
				}
				order <- id
			}()
			synctest.Wait()
		}
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		if id := <-order; id != 2 || time.Since(started) != time.Hour {
			t.Fatalf("canceled head consumed future capacity or changed FIFO: %d %v", id, time.Since(started))
		}
		if id := <-order; id != 3 || time.Since(started) != time.Hour+time.Second/8 {
			t.Fatalf("next admission ignored FIFO or rate: %d %v", id, time.Since(started))
		}
		if len(budget.waiting) != 0 {
			t.Fatal("joined queue retained waiters")
		}
	})
}

func TestSnapshotBackoffExtendsAlreadyWaitingAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := newSnapshotBudget()
		if err := budget.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- budget.Wait(t.Context()) }()
		synctest.Wait()
		budget.backoff(time.Now().Add(2 * time.Second))
		time.Sleep(time.Second)
		select {
		case err := <-done:
			t.Fatalf("request bypassed later Retry-After: %v", err)
		default:
		}
		time.Sleep(time.Second)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSnapshotFIFOAllowsAllConfiguredWaitersToMakeProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := newSnapshotBudget()
		start := time.Now()
		budget.backoff(start.Add(time.Second))
		done := make(chan int, 98)
		for id := range 98 {
			go func() {
				if err := budget.Wait(t.Context()); err != nil {
					t.Error(err)
				}
				done <- id
			}()
			synctest.Wait()
		}
		for expected := range 98 {
			if id := <-done; id != expected {
				t.Fatalf("configured waiter starved: got %d want %d", id, expected)
			}
		}
		if elapsed := time.Since(start); elapsed != time.Second+97*(time.Second/8) {
			t.Fatalf("shared rate changed: %v", elapsed)
		}
	})
}
