package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"

	"go.viam.com/test"
)

func TestIsExpectedPTYClose(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	test.That(t, isExpectedPTYClose(ctx, io.EOF), test.ShouldBeTrue)
	test.That(t, isExpectedPTYClose(ctx, fmt.Errorf("write /dev/ptmx: %w", os.ErrClosed)), test.ShouldBeTrue)
	test.That(t, isExpectedPTYClose(ctx, &os.PathError{Op: "read", Path: "/dev/ptmx", Err: syscall.EIO}), test.ShouldBeTrue)
	test.That(t, isExpectedPTYClose(canceled, errors.New("anything")), test.ShouldBeTrue)
	test.That(t, isExpectedPTYClose(ctx, &os.PathError{Op: "read", Path: "/dev/ptmx", Err: syscall.EBADF}), test.ShouldBeFalse)
	test.That(t, isExpectedPTYClose(ctx, errors.New("boom")), test.ShouldBeFalse)
}
