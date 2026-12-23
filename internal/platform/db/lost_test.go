package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// timeoutErr is a network timeout that wraps a cause, the form in which pgx
// reports a statement interrupted because its context ended.
type timeoutErr struct{ cause error }

func (e timeoutErr) Error() string   { return "timeout: " + e.cause.Error() }
func (e timeoutErr) Timeout() bool   { return true }
func (e timeoutErr) Temporary() bool { return true }
func (e timeoutErr) Unwrap() error   { return e.cause }

var _ net.Error = timeoutErr{}

// TestLost covers what counts as a lost database connection: a restart, a
// refused connection and a broken stream do; a statement cut short because
// its own request ended does not, and neither does an ordinary SQL error.
func TestLost(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"no error":                 {nil, false},
		"admin shutdown":           {&pgconn.PgError{Code: "57P01"}, true},
		"cannot connect now":       {&pgconn.PgError{Code: "57P03"}, true},
		"connection exception":     {&pgconn.PgError{Code: "08006"}, true},
		"unique violation":         {&pgconn.PgError{Code: "23505"}, false},
		"no rows":                  {pgx.ErrNoRows, false},
		"stream ended":             {fmt.Errorf("receive: %w", io.ErrUnexpectedEOF), true},
		"network timeout":          {timeoutErr{errors.New("i/o timeout")}, true},
		"closed connection":        {errors.New("conn closed"), true},
		"client went away":         {timeoutErr{context.Canceled}, false},
		"request ran out of time":  {timeoutErr{context.DeadlineExceeded}, false},
		"cancelled, wrapped twice": {fmt.Errorf("query: %w", timeoutErr{context.Canceled}), false},
	} {
		if got := Lost(c.err); got != c.want {
			t.Errorf("%s: Lost = %v, want %v", name, got, c.want)
		}
	}
}

// TestPoolIsNotResetByAnEndedRequest covers the tracer that resets the pool:
// it leaves the pool alone when the statement failed because its request
// ended, whatever the error looks like.
func TestPoolIsNotResetByAnEndedRequest(t *testing.T) {
	r := &resetOnLoss{}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	r.TraceQueryEnd(ended, nil, pgx.TraceQueryEndData{Err: io.ErrUnexpectedEOF})
	r.TraceQueryEnd(context.Background(), nil, pgx.TraceQueryEndData{Err: timeoutErr{context.Canceled}})
	if r.last.Load() != 0 {
		t.Fatal("an ended request counted as a lost database connection")
	}
	r.TraceQueryEnd(context.Background(), nil, pgx.TraceQueryEndData{Err: io.ErrUnexpectedEOF})
	if r.last.Load() == 0 {
		t.Fatal("a broken stream did not count as a lost database connection")
	}
}
