package partition

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
)

// Ticket binds a zero-based partition index to one job and snapshot.
type Ticket struct {
	JobID, Revision string
	Index           int
}

type Partial struct {
	Ticket Ticket
	Result Result
}

type Result struct {
	RowsCount   string  `json:"rows_count"`
	ValuesCount string  `json:"values_count"`
	Total       *string `json:"total"`
}

// Run issues each ticket at most once. On failure it cancels outstanding
// calls and waits for them to return, so execute must honor its context.
func Run(ctx context.Context, jobID, revision string, parts, parallelism int, execute func(context.Context, Ticket) (Partial, error)) (Result, error) {
	if strings.TrimSpace(jobID) == "" || strings.TrimSpace(revision) == "" || execute == nil ||
		parts < 2 || parts > 32 || parallelism < 1 || parallelism > min(parts, 8) {
		return Result{}, errors.New("partition: invalid job parameters")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	queue := make(chan Ticket, parts)
	for i := range parts {
		queue <- Ticket{JobID: jobID, Revision: revision, Index: i}
	}
	close(queue)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var aggregate reduction
	for range parallelism {
		wg.Go(func() {
			for ticket := range queue {
				if ctx.Err() != nil {
					return
				}
				partial, err := execute(ctx, ticket)
				if err != nil {
					cancel(fmt.Errorf("partition %d: %w", ticket.Index+1, err))
					return
				}
				// Each queue entry is unique. Matching the exact issued ticket
				// also rejects duplicates and swapped responses.
				if partial.Ticket != ticket {
					cancel(errors.New("partition: mismatched ticket"))
					return
				}
				mu.Lock()
				err = aggregate.add(partial.Result)
				if err != nil {
					cancel(fmt.Errorf("partition %d: %w", ticket.Index+1, err))
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return Result{}, err
	}
	if aggregate.completed != parts {
		return Result{}, errors.New("partition: incomplete job")
	}
	result := Result{
		RowsCount:   strconv.FormatInt(aggregate.rows, 10),
		ValuesCount: strconv.FormatInt(aggregate.values, 10),
	}
	if aggregate.values > 0 {
		total := aggregate.sum.String()
		result.Total = &total
	}
	return result, nil
}

type reduction struct {
	completed    int
	rows, values int64
	sum          big.Int
}

func canonicalCount(s string) (int64, bool) {
	if len(s) > 19 {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == s
}

func (r *reduction) add(part Result) error {
	rows, rowsOK := canonicalCount(part.RowsCount)
	values, valuesOK := canonicalCount(part.ValuesCount)
	if !rowsOK || !valuesOK || values > rows {
		return errors.New("invalid counts")
	}
	if rows > math.MaxInt64-r.rows {
		return errors.New("count overflow")
	}
	if (part.Total == nil) != (values == 0) {
		return errors.New("inconsistent NULL sum")
	}
	if values > 0 {
		s := *part.Total
		var total big.Int
		if len(s) > 40 {
			return errors.New("sum too long")
		}
		if _, ok := total.SetString(s, 10); !ok || total.String() != s {
			return errors.New("invalid sum")
		}
		// These bounds are tighter than signed 128-bit limits. They hold
		// for the merged sum too, since merged values <= rows <= MaxInt64.
		count := big.NewInt(values)
		lo := new(big.Int).Mul(count, big.NewInt(math.MinInt64))
		hi := new(big.Int).Mul(count, big.NewInt(math.MaxInt64))
		if total.Cmp(lo) < 0 || total.Cmp(hi) > 0 {
			return errors.New("sum outside possible range")
		}
		r.sum.Add(&r.sum, &total)
	}
	r.rows += rows
	r.values += values
	r.completed++
	return nil
}
