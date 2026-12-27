package partition

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func runTotal(s string) *string { return &s }

func TestRunReduction(t *testing.T) {
	empty := Result{"0", "0", nil}
	nulls := Result{"3", "0", nil}
	for _, tc := range []struct {
		name  string
		parts []Result
		want  Result
	}{
		{"empty", []Result{empty, empty}, empty},
		{"all null", []Result{empty, nulls}, nulls},
		{"zero sum", []Result{{"1", "1", runTotal("-8")}, nulls, {"2", "1", runTotal("8")}}, Result{"6", "2", runTotal("0")}},
		{"wide positive", []Result{{"1", "1", runTotal("9223372036854775807")}, {"1", "1", runTotal("9223372036854775807")}}, Result{"2", "2", runTotal("18446744073709551614")}},
		{"wide negative", []Result{{"2", "2", runTotal("-18446744073709551616")}, {"1", "1", runTotal("-1")}}, Result{"3", "3", runTotal("-18446744073709551617")}},
		{"max count", []Result{{"9223372036854775807", "9223372036854775807", runTotal("85070591730234615847396907784232501249")}, empty}, Result{"9223372036854775807", "9223372036854775807", runTotal("85070591730234615847396907784232501249")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Run(t.Context(), "job", "rev", len(tc.parts), 2, func(_ context.Context, ticket Ticket) (Partial, error) {
				return Partial{ticket, tc.parts[ticket.Index]}, nil
			})
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("unexpected reduction: %+v, %v", got, err)
			}
		})
	}
}

func TestRunInvalidResult(t *testing.T) {
	for _, bad := range []Result{
		{"", "0", nil}, {"-1", "0", nil}, {"01", "0", nil}, {"9223372036854775808", "0", nil},
		{"1", "-0", nil}, {"1", "+1", runTotal("1")}, {"1", "2", runTotal("0")},
		{"1", "0", runTotal("0")}, {"1", "1", nil},
		{"1", "1", runTotal("")}, {"1", "1", runTotal("-0")}, {"1", "1", runTotal("+1")},
		{"1", "1", runTotal("01")}, {"1", "1", runTotal(" 1")}, {"1", "1", runTotal("1.0")},
		{"1", "1", runTotal("9223372036854775808")}, {"2", "2", runTotal("-18446744073709551617")},
		{"1", "1", runTotal("170141183460469231731687303715884105728")},
		{"1", "1", runTotal("-170141183460469231731687303715884105729")},
		{"1", "1", runTotal("10000000000000000000000000000000000000000")},
		{"9223372036854775807", "0", nil}, // first partition already contributed one row
	} {
		got, err := Run(t.Context(), "job", "rev", 2, 1, func(_ context.Context, ticket Ticket) (Partial, error) {
			if ticket.Index == 0 {
				return Partial{ticket, Result{"1", "0", nil}}, nil
			}
			return Partial{ticket, bad}, nil
		})
		if err == nil || got != (Result{}) {
			t.Errorf("accepted %+v or returned partial data", bad)
		}
	}
}

func TestRunTicketIntegrity(t *testing.T) {
	for _, bad := range []Ticket{
		{"other", "rev", 1}, {"job", "other", 1}, {"job", "rev", 0}, {"job", "rev", -1}, {"job", "rev", 2}, {},
	} {
		got, err := Run(t.Context(), "job", "rev", 2, 1, func(_ context.Context, ticket Ticket) (Partial, error) {
			if ticket.Index == 1 {
				ticket = bad
			}
			return Partial{ticket, Result{"1", "0", nil}}, nil
		})
		if err == nil || got != (Result{}) {
			t.Errorf("accepted ticket %+v or returned partial data", bad)
		}
	}
	got, err := Run(t.Context(), "job", "rev", 2, 1, func(_ context.Context, ticket Ticket) (Partial, error) {
		if ticket.Index == 1 {
			runtime.Goexit() // worker exited without returning a response
		}
		return Partial{ticket, Result{"1", "0", nil}}, nil
	})
	if err == nil || got != (Result{}) {
		t.Fatal("missing response did not fail closed")
	}
}

func TestRunParameters(t *testing.T) {
	var calls atomic.Int32
	execute := func(context.Context, Ticket) (Partial, error) {
		calls.Add(1)
		return Partial{}, nil
	}
	for _, tc := range []struct {
		job, revision      string
		parts, parallelism int
	}{
		{"", "rev", 2, 1}, {"job", " ", 2, 1}, {"job", "rev", 1, 1}, {"job", "rev", 33, 1},
		{"job", "rev", 2, 0}, {"job", "rev", 2, 3}, {"job", "rev", 10, 9},
	} {
		if _, err := Run(t.Context(), tc.job, tc.revision, tc.parts, tc.parallelism, execute); err == nil {
			t.Errorf("accepted %+v", tc)
		}
	}
	if _, err := Run(t.Context(), "job", "rev", 2, 1, nil); err == nil {
		t.Error("accepted nil execute")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Run(ctx, "job", "rev", 2, 1, execute); !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("unexpected calls %d or error %v", calls.Load(), err)
	}
}

func TestRunParallelism(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan Ticket, 32)
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, err := Run(t.Context(), "job", "rev", 32, 8, func(_ context.Context, ticket Ticket) (Partial, error) {
				started <- ticket
				<-release
				return Partial{ticket, Result{"1", "0", nil}}, nil
			})
			if err != nil || got != (Result{"32", "0", nil}) {
				t.Errorf("got %+v, %v", got, err)
			}
		}()
		synctest.Wait()
		if len(started) != 8 {
			t.Errorf("started %d partitions, want 8", len(started))
		}
		close(release)
		<-done
		close(started)
		seen := map[Ticket]bool{}
		for ticket := range started {
			seen[ticket] = true
		}
		for i := range 32 {
			if !seen[Ticket{"job", "rev", i}] {
				t.Errorf("missing partition %d", i)
			}
		}
	})
}

type runFailure struct{}

func (*runFailure) Error() string { return "executor failed" }

func TestRunCancelAndJoin(t *testing.T) {
	for _, mode := range []string{"executor", "parent", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				fail := make(chan struct{})
				release := make(chan struct{})
				done := make(chan struct{})
				var calls, canceled atomic.Int32
				origin := &runFailure{}
				var got Result
				var err error
				go func() {
					defer close(done)
					got, err = Run(ctx, "job", "rev", 8, 3, func(ctx context.Context, ticket Ticket) (Partial, error) {
						calls.Add(1)
						if ticket.Index == 0 {
							<-fail
							if mode == "executor" {
								return Partial{}, origin
							}
							if mode == "invalid" {
								return Partial{ticket, Result{}}, nil
							}
						}
						<-ctx.Done()
						canceled.Add(1)
						<-release
						return Partial{ticket, Result{"1", "0", nil}}, nil
					})
				}()
				synctest.Wait()
				want := int32(2)
				if mode == "parent" {
					cancel()
					want = 3
				}
				close(fail)
				synctest.Wait()
				if canceled.Load() != want {
					t.Errorf("canceled %d, want %d", canceled.Load(), want)
					cancel()
				}
				select {
				case <-done:
					t.Error("returned before siblings finished")
				default:
				}
				close(release)
				<-done
				if err == nil || got != (Result{}) || calls.Load() != 3 {
					t.Fatalf("got %+v, %v after %d calls", got, err, calls.Load())
				}
				var cause *runFailure
				if mode == "executor" && (!errors.As(err, &cause) || cause != origin) {
					t.Errorf("lost originating error: %v", err)
				}
				if mode == "parent" && !errors.Is(err, context.Canceled) {
					t.Errorf("lost parent cancellation: %v", err)
				}
			})
		})
	}
}
