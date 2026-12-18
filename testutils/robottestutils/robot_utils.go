// Package robottestutils provides helper functions in testing
package robottestutils

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v3/process"
	"go.uber.org/zap/zaptest/observer"
	"go.viam.com/test"
	"go.viam.com/utils/pexec"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/robot/client"
	weboptions "go.viam.com/rdk/robot/web/options"
	rtestutils "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/utils"
)

// MDNSAvailable reports whether mDNS (multicast DNS) can be relied on in this test process.
//
// Dialing a server by its FQDN resolves over mDNS, which relies on multicast. That is unreliable
// under QEMU on the emulated 32-bit armhf CI runner: qemu-user does not implement the multicast
// socket options mDNS needs, so registration/resolution fails and FQDN dials hang. Tests should
// gate FQDN/mDNS dials on this and fall back to a direct address on unsupported arches, so we keep
// coverage without masking real mDNS bugs on other platforms.
func MDNSAvailable() bool {
	return runtime.GOARCH != "arm"
}

// CreateBaseOptionsAndListener creates a new web options with random port as listener.
func CreateBaseOptionsAndListener(tb testing.TB) (weboptions.Options, net.Listener, string) {
	tb.Helper()
	var listener net.Listener = testutils.ReserveRandomListener(tb)
	options := weboptions.New()
	options.Network.BindAddress = ""
	options.Network.Listener = listener
	addr := listener.Addr().String()
	return options, listener, addr
}

// NewRobotClient creates a new robot client with a certain address.
func NewRobotClient(
	tb testing.TB, logger logging.Logger, addr string, dur time.Duration, opts ...client.RobotClientOption,
) *client.RobotClient {
	tb.Helper()
	// start robot client
	ctx := context.Background()
	defaultOpts := []client.RobotClientOption{
		client.WithRefreshEvery(dur),
		client.WithCheckConnectedEvery(5 * dur),
		client.WithReconnectEvery(dur),
	}
	robotClient, err := client.New(
		ctx,
		addr,
		logger,
		append(defaultOpts, opts...)...,
	)
	test.That(tb, err, test.ShouldBeNil)
	tb.Cleanup(func() {
		test.That(tb, robotClient.Close(ctx), test.ShouldBeNil)
	})
	return robotClient
}

// MakeTempConfig writes a config.Config object to a temporary file for testing.
func MakeTempConfig(t *testing.T, cfg *config.Config, logger logging.Logger) (string, error) {
	if err := cfg.Ensure(false, logger); err != nil {
		return "", err
	}
	output, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	file, err := os.CreateTemp(t.TempDir(), "fake-*")
	if err != nil {
		return "", err
	}
	_, err = file.Write(output)
	if err != nil {
		return "", err
	}
	return file.Name(), file.Close()
}

// ServerProcessCfg is an opaque type used to configure the viam server
// started by [ServerAsSeparateProcess]. Use the opts arg to that function to
// customize the server process's behavior.
type ServerProcessCfg struct {
	processConfig pexec.ProcessConfig
	viamHome      string
}

// ServerProcessOption can be used to modify the behavior of ServerAsSeparateProcess.
type ServerProcessOption func(*ServerProcessCfg)

// WithoutRestart disables the automatic restart of the pexec library for the server process.
func WithoutRestart() ServerProcessOption {
	return func(cfg *ServerProcessCfg) {
		cfg.processConfig.OnUnexpectedExit = func(context.Context, int) bool { return false }
	}
}

// WithViamHome sets the path that will be used as the viam home directory. A
// temporary directory that is automatically removed at the end of the test is
// used by default.
func WithViamHome(path string) ServerProcessOption {
	return func(pc *ServerProcessCfg) {
		pc.viamHome = path
	}
}

// ServerAsSeparateProcess builds the viam server and returns an unstarted ManagedProcess for
// the built binary.
func ServerAsSeparateProcess(t *testing.T, cfgFileName string, logger logging.Logger, opts ...ServerProcessOption) pexec.ManagedProcess {
	serverPath := rtestutils.BuildViamServer(t)

	cfg := ServerProcessCfg{}
	for _, o := range opts {
		o(&cfg)
	}

	testTempHome := cfg.viamHome
	if testTempHome == "" {
		if runtime.GOOS == "windows" {
			// these end up very long in CI for windows, overriding to avoid 103-char limit.
			shortTmp := "c:/tmp"
			err := os.MkdirAll(shortTmp, 0o700)
			test.That(t, err, test.ShouldBeNil)
			//nolint: usetesting
			testTempHome, err = os.MkdirTemp(shortTmp, "viam-test-*")
			test.That(t, err, test.ShouldBeNil)
			t.Cleanup(func() { os.RemoveAll(testTempHome) }) //nolint:errcheck
		} else {
			// use a temporary home directory so that it doesn't collide with
			// the user's/other tests' viam home directory
			testTempHome = t.TempDir()
		}
	}
	args := []string{"-config", cfgFileName}

	cfg.processConfig = pexec.ProcessConfig{
		Name: serverPath,
		Args: args,
		CWD:  utils.ResolveFile("./"),
		Environment: map[string]string{
			"HOME":        testTempHome, // *NIX
			"USERPROFILE": testTempHome, // Windows
		},
		Log: true,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	server := pexec.NewManagedProcess(cfg.processConfig, logger)
	return server
}

// StopServerProcess stops a viam-server subprocess started by [ServerAsSeparateProcess] and
// asserts that it shut down cleanly.
//
// Prefer this to asserting on [pexec.ManagedProcess.Stop] directly. If the server has not been
// reaped a few seconds after its SIGTERM, pexec signals the whole process group to sweep up any
// orphaned children. A server that exited promptly but has not been reaped yet loses that race,
// and the sweep then reports on an empty process group rather than on how the shutdown went:
// Darwin returns EPERM while the exited process is still a zombie, and ESRCH once it has been
// reaped. Both mean the process is gone, which is what stopping it was for, so treat them as
// success — as modmanager already does for pexec.ProcessNotExistsError.
//
// It then waits, for up to [outputDrainTimeout], for the server's output to reach the test log.
func StopServerProcess(tb testing.TB, server pexec.ManagedProcess) {
	tb.Helper()
	defer drainServerOutput(tb, server)
	if err := server.Stop(); !processAlreadyGone(err) {
		test.That(tb, err, test.ShouldBeNil)
	}
}

// outputDrainTimeout bounds each wait for a subprocess's output to reach the test log.
const outputDrainTimeout = 10 * time.Second

// drainServerOutput waits for pexec to finish relaying a stopped server's output into the test
// log. Stop returns without waiting for that once it has had to SIGKILL the server, so without
// this the tail of the output, which is where a SIGQUIT goroutine dump lands, is lost when the
// test returns.
func drainServerOutput(tb testing.TB, server pexec.ManagedProcess) {
	tb.Helper()
	drained := make(chan struct{})
	go func() {
		server.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(outputDrainTimeout):
		tb.Logf("viam-server output still not drained %v after stopping it", outputDrainTimeout)
	}
}

// DumpModuleStacks sends SIGQUIT to each module process run by a viam-server started with
// [ServerAsSeparateProcess], so the Go runtime in each writes its goroutine stacks to stderr for
// viam-server to relay into the test log. Each module is signaled directly rather than through
// its process group, and this returns once viam-server has reaped them all. Call it while the
// server is still up: the relay goes down with the server, taking any dump still in flight.
func DumpModuleStacks(tb testing.TB, server pexec.ManagedProcess) {
	tb.Helper()
	serverPid, err := server.UnixPid()
	if err != nil {
		tb.Logf("cannot dump module stacks, viam-server has no pid: %v", err)
		return
	}
	serverProc, err := process.NewProcess(int32(serverPid))
	if err != nil {
		tb.Logf("cannot dump module stacks, viam-server process %d not found: %v", serverPid, err)
		return
	}
	modules, err := serverProc.Children()
	if err != nil {
		tb.Logf("cannot dump module stacks, failed to list children of viam-server process %d: %v", serverPid, err)
		return
	}
	for _, mod := range modules {
		tb.Logf("sending SIGQUIT to module process %d to dump its goroutine stacks", mod.Pid)
		if err := mod.SendSignal(syscall.SIGQUIT); err != nil {
			tb.Logf("failed to send SIGQUIT to module process %d: %v", mod.Pid, err)
		}
	}
	deadline := time.Now().Add(outputDrainTimeout)
	for _, mod := range modules {
		for {
			if exists, err := process.PidExists(mod.Pid); err != nil || !exists {
				break
			}
			if time.Now().After(deadline) {
				tb.Logf("module process %d still not reaped %v after SIGQUIT", mod.Pid, outputDrainTimeout)
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// processAlreadyGone reports whether err is pexec saying there was nothing left to signal
// rather than a genuine failure to stop the process.
func processAlreadyGone(err error) bool {
	var notExists *pexec.ProcessNotExistsError
	if errors.As(err, &notExists) {
		return true
	}
	// pexec wraps the raw errno from its kill(2) on the process group.
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == syscall.ESRCH || errno == syscall.EPERM)
}

// WaitForServing will scan the logs in the `observer` input until seeing a "serving" or "error
// serving web" message. For added accuracy, it also checks that the port a test is expecting to
// start a server on matches the one in the log message.
//
// WaitForServing will return true if the server has started successfully in the allotted time, and
// false otherwise.
func WaitForServing(observer *observer.ObservedLogs, port int) bool {
	// Message:"\n\\_ 2024-02-07T20:47:03.576Z\tINFO\trobot_server\tweb/web.go:598\tserving\t{\"url\":\"http://127.0.0.1:20000\"}"
	successRegex := regexp.MustCompile(fmt.Sprintf("\tserving\t.*:%d\"", port))
	//nolint: lll
	// Message:"\n\\_ 2024-02-02T14:43:02.862Z\tERROR\trobot_server\tserver/entrypoint.go:177\terror serving web\t{\"error\":\"listen tcp 127.0.0.1:8090: bind: address already in use\"}"
	failRegex := regexp.MustCompile(fmt.Sprintf("\terror serving web\t.*:%d:", port))
	lastSeenLogIdx := 0
	for tryNum := 0; tryNum < 60; tryNum++ {
		// `ObservedLogs.All` does not "consume" the logs it is holding internally (whereas
		// `ObservedLogs.TakeAll` does). Some tests assert on logs that happen prior to serving on
		// an address. We could scan all the logs on each pass. But instead we introduce the
		// optimization of only scanning logs that were new since the last scan with
		// `lastSeenLogIdx`.
		newLogs := observer.All()[lastSeenLogIdx:]
		lastSeenLogIdx += len(newLogs)
		for _, log := range newLogs {
			switch {
			case successRegex.MatchString(log.Message):
				return true
			case failRegex.MatchString(log.Message):
				return false
			default:
			}
		}
		time.Sleep(time.Second)
	}

	return false
}
