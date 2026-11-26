package retry

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBackoffWithMaxDurationCancelsInFlightAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attemptErr := errors.New("attempt interrupted")
		err := Fibonacci(time.Second).WithMaxDuration(time.Second).Do(t.Context(), func(ctx context.Context) error {
			<-ctx.Done()
			return RetryableError(attemptErr)
		})

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, attemptErr)
	})
}
