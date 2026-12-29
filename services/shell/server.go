package shell

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/viamrobotics/webrtc/v3"
	"go.uber.org/multierr"
	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/service/shell/v1"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/resource"
)

// serviceServer implements the contract from shell.proto.
type serviceServer struct {
	pb.UnimplementedShellServiceServer
	coll   resource.APIResourceGetter[Service]
	logger logging.Logger
}

// NewRPCServiceServer constructs a framesystem gRPC service server.
// It is intentionally untyped to prevent use outside of tests.
func NewRPCServiceServer(coll resource.APIResourceGetter[Service], logger logging.Logger) interface{} {
	// Scope copy/shell diagnostics under a "shell" sublogger so they're easy to find and filter on
	// the machine Logs page, rather than emitting under the bare root logger.
	if logger != nil {
		logger = logger.Sublogger("shell")
	}
	return &serviceServer{coll: coll, logger: logger}
}

// Activity names of the audit events emitted for access through the shell service.
const (
	shellActivity    = "shell"
	fileCopyActivity = "file_copy"
)

// audit records one use of the shell service as activity events that share an ID and the identity
// of the caller, so that the events of a single shell session or file copy can be paired and
// attributed.
type audit struct {
	logger   logging.Logger
	activity string
	fields   []any
	start    time.Time
}

// newAudit starts the audit of a request to the shell service named name made with ctx.
func (server *serviceServer) newAudit(ctx context.Context, activity, name string) *audit {
	fields := append([]any{"audit_id", uuid.NewString(), "name", name}, rdkgrpc.AuditLogFields(ctx)...)
	return &audit{logger: server.logger, activity: activity, fields: fields, start: time.Now()}
}

func (a *audit) event(event string, keysAndValues ...any) {
	if a.logger == nil {
		return
	}
	a.logger.Activity(a.activity, event, append(slices.Clip(a.fields), keysAndValues...)...)
}

// end emits the terminal event of the audit: failEvent with the error if err is set, otherwise
// okEvent.
func (a *audit) end(okEvent, failEvent string, err error, keysAndValues ...any) {
	keysAndValues = append(keysAndValues, "duration_s", math.Round(time.Since(a.start).Seconds()*1000)/1000)
	if err != nil {
		a.event(failEvent, append(keysAndValues, "error", err.Error())...)
		return
	}
	a.event(okEvent, keysAndValues...)
}

// copyTransportSnapshot reads the WebRTC/SCTP transport state for the connection serving ctx, if
// it is a WebRTC connection. connID matches the key used for this connection in the server's FTDC,
// so a copy log can be correlated to that connection's cwnd/rwnd series. Returns ok=false for a
// non-WebRTC (direct/local) connection, which has no such stats.
func copyTransportSnapshot(ctx context.Context) (connID string, bytesSent, bytesReceived uint64, ok bool) {
	peerConn, has := rpc.ContextPeerConnection(ctx)
	if !has || peerConn == nil {
		return "", 0, 0, false
	}
	for _, stat := range peerConn.GetStats() {
		switch typed := stat.(type) {
		case webrtc.PeerConnectionStats:
			connID = typed.ID
		case webrtc.SCTPTransportStats:
			bytesSent, bytesReceived, ok = typed.BytesSent, typed.BytesReceived, true
		}
	}
	return connID, bytesSent, bytesReceived, ok && connID != ""
}

// logCopySummary emits a single structured log line per file-copy RPC so copies are visible in
// machine logs and can be correlated with the per-connection SCTP stats in FTDC via conn_id.
// transport_mb is the SCTP megabyte delta over the copy (received for a copy to the machine, sent
// for a copy from it); transport fields are omitted for non-WebRTC connections.
func (server *serviceServer) logCopySummary(
	direction, target string, preserve bool, dur time.Duration, connID string, transportBytes uint64, haveTransport bool, copyErr error,
) {
	if server.logger == nil {
		return
	}
	round3 := func(f float64) float64 { return math.Round(f*1000) / 1000 }
	secs := dur.Seconds()
	keysAndValues := []any{
		"direction", direction,
		"target", target,
		"preserve", preserve,
		"duration_s", round3(secs),
	}
	if haveTransport {
		mb := float64(transportBytes) / 1e6
		var mbPerSec float64
		if secs > 0 {
			mbPerSec = mb / secs
		}
		keysAndValues = append(keysAndValues,
			"conn_id", connID, "transport_mb", round3(mb), "throughput_mb_per_s", round3(mbPerSec))
	}
	if copyErr != nil {
		server.logger.Warnw("shell file copy failed", append(keysAndValues, "error", copyErr)...)
		return
	}
	server.logger.Infow("shell file copy completed", keysAndValues...)
}

func (server *serviceServer) Shell(srv pb.ShellService_ShellServer) (retErr error) {
	firstMsg := true
	req, err := srv.Recv()
	if err != nil {
		return err
	}
	svc, err := server.coll.Resource(req.Name)
	if err != nil {
		return err
	}
	shellAudit := server.newAudit(srv.Context(), shellActivity, req.Name)
	input, oobInput, output, err := svc.Shell(srv.Context(), req.Extra.AsMap())
	if err != nil {
		shellAudit.end("", "fail", err)
		return err
	}
	shellAudit.event("open")
	var bytesIn, bytesOut atomic.Uint64
	defer func() {
		closeErr := retErr
		if closeErr != nil && isClientGone(srv.Context(), closeErr) {
			// The caller hanging up is how most sessions end, not a failure of the session.
			closeErr = nil
		}
		shellAudit.end("close", "close", closeErr, "bytes_in", bytesIn.Load(), "bytes_out", bytesOut.Load())
	}()

	inDone := make(chan error)
	outDone := make(chan struct{})
	defer func() {
		retErr = multierr.Combine(retErr, <-inDone)
	}()

	utils.PanicCapturingGo(func() {
		defer close(inDone)

		for {
			if firstMsg {
				firstMsg = false
				err = nil
				req.Extra = nil
			} else {
				req, err = srv.Recv()
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					close(input)
					break
				}
				inDone <- err
				return
			}

			if req.Extra != nil {
				ext := req.Extra.AsMap()
				if len(ext) != 0 {
					select {
					case oobInput <- ext:
					case <-outDone:
						close(input)
						return
					case <-srv.Context().Done():
						inDone <- srv.Context().Err()
						return
					}
				}
			}
			if len(req.DataIn) == 0 {
				continue
			}

			bytesIn.Add(uint64(len(req.DataIn)))
			select {
			case input <- req.DataIn:
			case <-outDone:
				close(input)
				return
			case <-srv.Context().Done():
				inDone <- srv.Context().Err()
				return
			}
		}
	})

	defer close(outDone)
	for {
		select {
		case out, ok := <-output:
			if ok {
				bytesOut.Add(uint64(len(out.Output) + len(out.Error)))
				if err := srv.Send(&pb.ShellResponse{
					DataOut: out.Output,
					DataErr: out.Error,
					Eof:     out.EOF,
				}); err != nil {
					if isClientGone(srv.Context(), err) {
						server.logger.CDebugw(srv.Context(), "client closed shell stream", "error", err)
					} else {
						server.logger.CErrorw(srv.Context(), "error sending shell output to client", "error", err)
					}
					return err
				}
				if out.EOF {
					return nil
				}
			} else {
				return srv.Send(&pb.ShellResponse{
					Eof: true,
				})
			}
		case <-srv.Context().Done():
			return srv.Context().Err()
		}
	}
}

// isClientGone reports whether a send failed only because the client already disconnected.
func isClientGone(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, context.Canceled) {
		return true
	}
	code := status.Code(err)
	return code == codes.Canceled || code == codes.Unavailable
}

// CopyFilesToMachine is the server side RPC implementation of copying files to a machine.
// It'll receive the initial metadata of the request, call the underlying service's CopyFilesToMachine
// method, and forward files to its FileCopier via an RPC based FileReadCopier.
func (server *serviceServer) CopyFilesToMachine(srv pb.ShellService_CopyFilesToMachineServer) error {
	mdReq, err := srv.Recv()
	if err != nil {
		return err
	}
	md, ok := mdReq.Request.(*pb.CopyFilesToMachineRequest_Metadata)
	if !ok {
		return errors.New("expected copy request metadata")
	}
	svc, err := server.coll.Resource(md.Metadata.Name)
	if err != nil {
		return err
	}
	sourceType := CopyFilesSourceTypeFromProto(md.Metadata.SourceType)
	copyAudit := server.newAudit(srv.Context(), fileCopyActivity, md.Metadata.Name)
	copyAudit.event("start",
		"direction", "to_machine",
		"target", md.Metadata.Destination,
		"source_type", md.Metadata.SourceType.String(),
		"preserve", md.Metadata.Preserve,
	)
	fileCopier, err := svc.CopyFilesToMachine(
		srv.Context(),
		sourceType,
		md.Metadata.Destination,
		md.Metadata.Preserve,
		md.Metadata.Extra.AsMap(),
	)
	if err != nil {
		copyAudit.end("", "fail", err)
		var pathErr *fs.PathError
		var errno syscall.Errno
		if errors.As(err, &pathErr) && errors.As(pathErr.Err, &errno) && errno == syscall.EACCES {
			// we use an error code here so CLI can detect this case and give instructions
			return status.New(codes.PermissionDenied, err.Error()).Err()
		}
		return err
	}
	defer func() {
		utils.UncheckedError(fileCopier.Close(srv.Context()))
	}()

	// create a FileCopyReader that has a Read/Copy pipeline of:
	// CopyFilesToMachineClient->ShellRPCFileReadCopier->copier
	// ShellRPCFileReadCopier does the heavy lifting for us by handling fragmentation
	// and ordering of files coming in.
	reader := newShellRPCFileReadCopier(shellRPCCopyReaderTo{srv}, fileCopier)
	defer func() {
		utils.UncheckedError(reader.Close(srv.Context()))
	}()

	start := time.Now()
	connID, _, receivedBefore, okBefore := copyTransportSnapshot(srv.Context())
	copyErr := reader.ReadAll(srv.Context())
	_, _, receivedAfter, okAfter := copyTransportSnapshot(srv.Context())
	server.logCopySummary("to_machine", md.Metadata.Destination, md.Metadata.Preserve, time.Since(start),
		connID, receivedAfter-receivedBefore, okBefore && okAfter, copyErr)
	copyAudit.end("complete", "fail", copyErr)
	return copyErr
}

// CopyFilesFromMachine is the server side RPC implementation of copying files from a machine.
// It'll receive the initial metadata of the request, call the underlying service's CopyFilesFromMachine
// and allow it to copy files into the RPC based FileCopier connected to the calling client.
func (server *serviceServer) CopyFilesFromMachine(srv pb.ShellService_CopyFilesFromMachineServer) error {
	mdReq, err := srv.Recv()
	if err != nil {
		return err
	}
	md, ok := mdReq.Request.(*pb.CopyFilesFromMachineRequest_Metadata)
	if !ok {
		return errors.New("expected copy request metadata")
	}
	svc, err := server.coll.Resource(md.Metadata.Name)
	if err != nil {
		return err
	}

	copyAudit := server.newAudit(srv.Context(), fileCopyActivity, md.Metadata.Name)
	copyAudit.event("start",
		"direction", "from_machine",
		"target", strings.Join(md.Metadata.Paths, ","),
		"allow_recursion", md.Metadata.AllowRecursion,
		"preserve", md.Metadata.Preserve,
	)

	start := time.Now()
	connID, sentBefore, _, okBefore := copyTransportSnapshot(srv.Context())
	copyErr := svc.CopyFilesFromMachine(
		srv.Context(),
		md.Metadata.Paths,
		md.Metadata.AllowRecursion,
		md.Metadata.Preserve,
		newCopyFileFromMachineFactory(srv, md.Metadata.Preserve),
		md.Metadata.Extra.AsMap(),
	)
	_, sentAfter, _, okAfter := copyTransportSnapshot(srv.Context())
	server.logCopySummary("from_machine", strings.Join(md.Metadata.Paths, ","), md.Metadata.Preserve, time.Since(start),
		connID, sentAfter-sentBefore, okBefore && okAfter, copyErr)
	copyAudit.end("complete", "fail", copyErr)
	return copyErr
}

// DoCommand receives arbitrary commands.
func (server *serviceServer) DoCommand(ctx context.Context,
	req *commonpb.DoCommandRequest,
) (*commonpb.DoCommandResponse, error) {
	svc, err := server.coll.Resource(req.Name)
	if err != nil {
		return nil, err
	}
	return protoutils.DoFromResourceServer(ctx, svc, req)
}

// GetStatus returns the status of the shell service.
func (server *serviceServer) GetStatus(ctx context.Context, req *commonpb.GetStatusRequest) (*commonpb.GetStatusResponse, error) {
	res, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	return protoutils.GetStatusFromResourceServer(ctx, res, req)
}
