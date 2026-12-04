package cli

import (
	"testing"
	"time"

	"go.uber.org/goleak"
	testutilsext "go.viam.com/utils/testutils/ext"
)

// TestMain is used to control the execution of all tests run within this package (including _test packages).
func TestMain(m *testing.M) {
	// Each `go` command in CI finishes in under ~2m; failing a stalled one at 3m leaves
	// the package's 10m budget room to report which module request hung.
	goCmdTestTimeout = 3 * time.Minute
	testutilsext.VerifyTestMain(m, testutilsext.WithLeakOpt(goleak.IgnoreTopFunction("gopkg.in/natefinch/lumberjack%2ev2.(*Logger).millRun")))
}
