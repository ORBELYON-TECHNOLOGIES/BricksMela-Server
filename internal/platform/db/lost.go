package db

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Lost reports an error that means the database connection went away (a
// restart, a failover, a network break), not a problem with the statement:
// the request can be retried shortly.
func Lost(err error) bool {
	if err == nil {
		return false
	}
	// A statement cut short because its own request ended (the client went
	// away, or the request ran out of time) says nothing about the database.
	// pgx reports it as a timeout on the connection, which would otherwise
	// pass for a network error below.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		// 57P01 admin shutdown, 57P02 crash shutdown, 57P03 cannot connect
		// now, class 08 connection exceptions.
		return pg.Code == "57P01" || pg.Code == "57P02" || pg.Code == "57P03" || strings.HasPrefix(pg.Code, "08")
	}
	var connect *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connect) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		pgconn.SafeToRetry(err) || strings.Contains(err.Error(), "conn closed")
}

// resetOnLoss discards every pooled connection at the first sign of a lost
// one (at most once a second): after a database restart the others are
// almost certainly dead too, and each would otherwise fail one request
// before the pool noticed. A request that ended on its own does not count
// (see Lost): otherwise anyone could make the pool reconnect every second
// by opening requests and dropping them.
type resetOnLoss struct {
	inner pgx.QueryTracer
	pool  atomic.Pointer[pgxpool.Pool]
	last  atomic.Int64
}

func (r *resetOnLoss) TraceQueryStart(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if r.inner != nil {
		return r.inner.TraceQueryStart(ctx, c, data)
	}
	return ctx
}

func (r *resetOnLoss) TraceQueryEnd(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryEndData) {
	if r.inner != nil {
		r.inner.TraceQueryEnd(ctx, c, data)
	}
	if !Lost(data.Err) || ctx.Err() != nil {
		return
	}
	now := time.Now().UnixMilli()
	last := r.last.Load()
	if now-last < 1000 || !r.last.CompareAndSwap(last, now) {
		return
	}
	if p := r.pool.Load(); p != nil {
		slog.Warn("database connection lost: resetting the pool", "err", data.Err)
		// Idle connections close now; ones in use close when released.
		go p.Reset()
	}
}
