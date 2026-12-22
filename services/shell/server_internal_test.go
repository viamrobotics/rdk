package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"go.viam.com/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsClientGone(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	test.That(t, isClientGone(ctx, io.EOF), test.ShouldBeTrue)
	test.That(t, isClientGone(ctx, io.ErrClosedPipe), test.ShouldBeTrue)
	test.That(t, isClientGone(ctx, fmt.Errorf("send: %w", context.Canceled)), test.ShouldBeTrue)
	test.That(t, isClientGone(ctx, status.Error(codes.Canceled, "client went away")), test.ShouldBeTrue)
	test.That(t, isClientGone(ctx, status.Error(codes.Unavailable, "transport closing")), test.ShouldBeTrue)
	test.That(t, isClientGone(canceled, errors.New("anything")), test.ShouldBeTrue)
	test.That(t, isClientGone(ctx, status.Error(codes.Internal, "marshal failed")), test.ShouldBeFalse)
	test.That(t, isClientGone(ctx, errors.New("boom")), test.ShouldBeFalse)
}
