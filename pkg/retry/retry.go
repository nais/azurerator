package retry

import (
	"context"
	"time"

	"github.com/sethvargo/go-retry"
)

type Backoff struct {
	b           retry.Backoff
	maxDuration time.Duration
}

func RetryableError(err error) error {
	return retry.RetryableError(err)
}

func Fibonacci(base time.Duration) Backoff {
	if base <= 0 {
		base = 1 * time.Second
	}
	b := retry.NewFibonacci(base)

	return Backoff{
		b: b,
	}
}

func (in Backoff) WithMaxDuration(timeout time.Duration) Backoff {
	in.maxDuration = timeout
	return in
}

func (in Backoff) Do(ctx context.Context, f retry.RetryFunc) error {
	if in.maxDuration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.maxDuration)
		defer cancel()
	}
	return retry.Do(ctx, in.b, f)
}
