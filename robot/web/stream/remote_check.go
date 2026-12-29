package webstream

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.viam.com/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/camera"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/robot"
)

const (
	// remoteViewerRecheckInterval is how often viewers of cameras on forward_caller remotes are
	// re-checked with those remotes, which bounds how long a remote's revocation takes to apply.
	remoteViewerRecheckInterval = 30 * time.Second
	remoteCheckTimeout          = 10 * time.Second
	remoteVersionCacheTTL       = 5 * time.Minute
)

// minStreamCheckMajor and minStreamCheckMinor name the first release whose AddStream honors
// rdkgrpc.StreamCheckOnlyMetadataKey. An older remote ignores the header and starts a real stream,
// so it is never asked, and viewers of its cameras are not checked against its user_permissions.
//
// TODO: remove the version gate once releases before v1.23 are out of support.
const (
	minStreamCheckMajor = 1
	minStreamCheckMinor = 23
)

// versionHonorsStreamCheck reports whether a remote reporting version may be sent a check-only
// AddStream: a release at or after the minimum, or any dev build.
func versionHonorsStreamCheck(version string) bool {
	if strings.HasPrefix(version, "dev-") {
		return true
	}
	core, prerelease, _ := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	if strings.HasPrefix(prerelease, "dev") {
		return true
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return true
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil {
		return true
	}
	if major != minStreamCheckMajor {
		return major > minStreamCheckMajor
	}
	return minor >= minStreamCheckMinor
}

type remoteVersionCheck struct {
	honors    bool
	denied    bool
	errored   bool
	checkedAt time.Time
}

// remoteHonorsStreamCheck reports whether the named remote may be sent a check-only AddStream.
func (server *Server) remoteHonorsStreamCheck(ctx context.Context, remote string, rr robot.Robot) bool {
	server.remoteVersionsMu.Lock()
	cached, ok := server.remoteVersions[remote]
	server.remoteVersionsMu.Unlock()
	if ok && time.Since(cached.checkedAt) < remoteVersionCacheTTL {
		return cached.honors
	}

	ctx, cancel := context.WithTimeout(ctx, remoteCheckTimeout)
	defer cancel()
	check := remoteVersionCheck{honors: true, checkedAt: time.Now()}
	version, err := rr.Version(ctx)
	switch {
	case status.Code(err) == codes.PermissionDenied:
		// GetVersion is exempt from user_permissions in every release that honors the check-only
		// header, so only an older remote can deny it.
		check.honors = false
		check.denied = true
	case err != nil:
		check.errored = true
	default:
		check.honors = versionHonorsStreamCheck(version.Version)
	}
	if !ok || cached.honors != check.honors || cached.denied != check.denied || cached.errored != check.errored {
		switch {
		case check.denied:
			server.logger.Warnw("Remote denied GetVersion, so it predates per-viewer stream checks; viewers of its "+
				"cameras are not checked against its user_permissions", "remote", remote)
		case check.errored:
			server.logger.Warnw("Could not read remote's version; asking it to check viewers of its cameras anyway",
				"remote", remote, "error", err)
		case !check.honors:
			server.logger.Warnw("Remote predates per-viewer stream checks; viewers of its cameras are not checked "+
				"against its user_permissions", "remote", remote, "version", version.Version)
		}
	}

	server.remoteVersionsMu.Lock()
	server.remoteVersions[remote] = check
	server.remoteVersionsMu.Unlock()
	return check.honors
}

type addStreamChecker interface {
	CheckAddStream(context.Context) error
}

// remoteAddStreamChecker returns the forward_caller remote serving the named camera, its robot, and
// the camera's client to ask it through. The checker is nil for a local, unknown, or
// non-forward_caller camera.
func (server *Server) remoteAddStreamChecker(name string) (string, robot.Robot, addStreamChecker) {
	lr, ok := server.robot.(interface{ RemoteBySimpleName(string) (string, error) })
	if !ok {
		return "", nil, nil
	}
	remote, err := lr.RemoteBySimpleName(name)
	if err != nil || remote == "" {
		return "", nil, nil
	}
	rr, ok := server.robot.RemoteByName(remote)
	if !ok {
		return "", nil, nil
	}
	if fc, ok := rr.(interface{ ForwardCaller() bool }); !ok || !fc.ForwardCaller() {
		return "", nil, nil
	}
	cam, err := camera.FromProvider(server.robot, name)
	if err != nil {
		return "", nil, nil
	}
	checker, ok := cam.(addStreamChecker)
	if !ok {
		return "", nil, nil
	}
	return remote, rr, checker
}

// checkRemoteViewer asks the forward_caller remote serving the named camera, if any, whether caller
// and the chain it arrived with may AddStream the camera there.
func (server *Server) checkRemoteViewer(ctx context.Context, name string, caller rdkgrpc.Caller) error {
	remote, rr, checker := server.remoteAddStreamChecker(name)
	if checker == nil {
		return nil
	}
	if caller.InvalidProxyCallers {
		return status.Errorf(codes.PermissionDenied, "invalid %s metadata", rdkgrpc.ProxyCallerMetadataKey)
	}
	if !server.remoteHonorsStreamCheck(ctx, remote, rr) {
		return nil
	}
	ctx, cancel := context.WithTimeout(rdkgrpc.ContextWithProxyCaller(ctx, remote, caller), remoteCheckTimeout)
	defer cancel()
	return checker.CheckAddStream(ctx)
}

func (server *Server) startRecheckRemoteViewers() {
	server.activeBackgroundWorkers.Add(1)
	utils.ManagedGo(func() {
		for utils.SelectContextOrWait(server.closedCtx, remoteViewerRecheckInterval) {
			server.recheckRemoteViewers(server.closedCtx)
		}
	}, server.activeBackgroundWorkers.Done)
}

// recheckRemoteViewers asks forward_caller remotes again about every viewer of their cameras and
// removes the streams of viewers they now deny.
func (server *Server) recheckRemoteViewers(ctx context.Context) {
	type viewer struct {
		name   string
		caller rdkgrpc.Caller
	}
	viewers := map[string]viewer{}
	server.mu.RLock()
	for _, nameToPeerState := range server.activePeerStreams {
		for name, ps := range nameToPeerState {
			viewers[viewerKey(name, ps.authCaller)] = viewer{name: name, caller: ps.authCaller}
		}
	}
	server.mu.RUnlock()

	denied := map[string]bool{}
	for key, v := range viewers {
		err := server.remoteViewerCheck(ctx, v.name, v.caller)
		if status.Code(err) == codes.PermissionDenied {
			denied[key] = true
		} else if err != nil {
			server.logger.Debugw("Could not re-check video viewer with remote; keeping it", "name", v.name, "error", err)
		}
	}
	if len(denied) == 0 {
		return
	}
	server.removeStreams("Removing active video stream denied by remote on re-check",
		func(caller rdkgrpc.Caller, name string) bool {
			return !denied[viewerKey(name, caller)]
		})
}

// viewerKey identifies a viewer of a camera by the camera and the full chain the viewer arrived
// with, which is everything a remote's answer depends on.
func viewerKey(name string, caller rdkgrpc.Caller) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%t", name, rdkgrpc.ProxyCallerLabel(caller.Identity),
		strings.Join(caller.ProxyCallerLabels(), ","), caller.InvalidProxyCallers)
}
