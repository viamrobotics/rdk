package shell_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"go.uber.org/zap/zaptest/observer"
	pb "go.viam.com/api/service/shell/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/shell"
)

var errAuditTest = errors.New("no shell for you")

// auditShellService is a shell service whose shell echoes its input and whose copies transfer
// nothing.
type auditShellService struct {
	shell.Service
	err error
}

func (s *auditShellService) Shell(ctx context.Context, extra map[string]interface{}) (
	chan<- string, chan<- map[string]interface{}, <-chan shell.Output, error,
) {
	if s.err != nil {
		return nil, nil, nil, s.err
	}
	input := make(chan string)
	oobInput := make(chan map[string]interface{})
	output := make(chan shell.Output)
	go func() {
		defer close(output)
		for in := range input {
			output <- shell.Output{Output: in}
		}
	}()
	return input, oobInput, output, nil
}

func (s *auditShellService) CopyFilesToMachine(
	ctx context.Context, sourceType shell.CopyFilesSourceType, destination string, preserve bool, extra map[string]interface{},
) (shell.FileCopier, error) {
	return nil, s.err
}

func (s *auditShellService) CopyFilesFromMachine(
	ctx context.Context,
	paths []string,
	allowRecursion, preserve bool,
	copyFactory shell.FileCopyFactory,
	extra map[string]interface{},
) error {
	return s.err
}

// auditStream serves a fixed sequence of requests, then EOF, and discards responses.
type auditStream[Req, Resp any] struct {
	grpc.ServerStream
	ctx  context.Context
	reqs []*Req
}

func (s *auditStream[Req, Resp]) Context() context.Context { return s.ctx }

func (s *auditStream[Req, Resp]) Recv() (*Req, error) {
	if len(s.reqs) == 0 {
		return nil, io.EOF
	}
	req := s.reqs[0]
	s.reqs = s.reqs[1:]
	return req, nil
}

func (s *auditStream[Req, Resp]) Send(*Resp) error { return nil }

func auditCallerContext() context.Context {
	return rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{
		Entity:       "fusionauth-subject",
		AuthMetadata: map[string]string{"app_user_id": "u1", "email": "someone@example.com"},
	})
}

func newAuditServer(t *testing.T, svc shell.Service) (pb.ShellServiceServer, *observer.ObservedLogs) {
	t.Helper()
	logger, _ := logging.NewObservedTestLogger(t)
	activityLogs := logging.NewObservedActivityLogger(t, logger)
	server, err := newServer(map[resource.Name]shell.Service{testSvcName1: svc}, logger)
	test.That(t, err, test.ShouldBeNil)
	return server, activityLogs
}

// auditEvents returns the fields of the observed activity events, after checking that they are
// the expected events of one audited request by the test caller.
func auditEvents(t *testing.T, logs *observer.ObservedLogs, activity string, events ...string) []map[string]interface{} {
	t.Helper()
	all := logs.TakeAll()
	test.That(t, all, test.ShouldHaveLength, len(events))
	fields := make([]map[string]interface{}, 0, len(all))
	for i, entry := range all {
		f := entry.ContextMap()
		test.That(t, f["activity"], test.ShouldEqual, activity)
		test.That(t, f["event"], test.ShouldEqual, events[i])
		test.That(t, f["name"], test.ShouldEqual, testSvcName1.ShortName())
		test.That(t, f["auth_type"], test.ShouldEqual, "app-user-id")
		test.That(t, f["auth_id"], test.ShouldEqual, "u1")
		test.That(t, f["email"], test.ShouldEqual, "someone@example.com")
		test.That(t, f["audit_id"], test.ShouldNotBeEmpty)
		test.That(t, f["audit_id"], test.ShouldEqual, all[0].ContextMap()["audit_id"])
		fields = append(fields, f)
	}
	return fields
}

func TestServerShellAudit(t *testing.T) {
	svc := &auditShellService{}
	server, logs := newAuditServer(t, svc)
	name := testSvcName1.ShortName()

	t.Run("session", func(t *testing.T) {
		err := server.Shell(&auditStream[pb.ShellRequest, pb.ShellResponse]{
			ctx: auditCallerContext(),
			reqs: []*pb.ShellRequest{
				{Name: name, DataIn: "ls\n"},
				{Name: name, DataIn: "exit\n"},
			},
		})
		test.That(t, err, test.ShouldBeNil)

		events := auditEvents(t, logs, "shell", "open", "close")
		test.That(t, events[1]["bytes_in"], test.ShouldEqual, 8)
		test.That(t, events[1]["bytes_out"], test.ShouldEqual, 8)
		test.That(t, events[1]["duration_s"], test.ShouldNotBeNil)
		_, hasErr := events[1]["error"]
		test.That(t, hasErr, test.ShouldBeFalse)
	})

	t.Run("failure to open", func(t *testing.T) {
		svc.err = errAuditTest
		defer func() { svc.err = nil }()
		err := server.Shell(&auditStream[pb.ShellRequest, pb.ShellResponse]{
			ctx:  auditCallerContext(),
			reqs: []*pb.ShellRequest{{Name: name}},
		})
		test.That(t, err, test.ShouldBeError, errAuditTest)

		events := auditEvents(t, logs, "shell", "fail")
		test.That(t, events[0]["error"], test.ShouldEqual, errAuditTest.Error())
	})

	t.Run("stream that never sends a request", func(t *testing.T) {
		err := server.Shell(&auditStream[pb.ShellRequest, pb.ShellResponse]{ctx: auditCallerContext()})
		test.That(t, err, test.ShouldBeError, io.EOF)
		test.That(t, logs.TakeAll(), test.ShouldBeEmpty)
	})
}

func TestServerCopyFilesAudit(t *testing.T) {
	svc := &auditShellService{}
	server, logs := newAuditServer(t, svc)
	name := testSvcName1.ShortName()

	fromMachine := func() error {
		return server.CopyFilesFromMachine(&auditStream[pb.CopyFilesFromMachineRequest, pb.CopyFilesFromMachineResponse]{
			ctx: auditCallerContext(),
			reqs: []*pb.CopyFilesFromMachineRequest{{
				Request: &pb.CopyFilesFromMachineRequest_Metadata{Metadata: &pb.CopyFilesFromMachineRequestMetadata{
					Name:           name,
					Paths:          []string{"/etc/hosts", "/var/log"},
					AllowRecursion: true,
				}},
			}},
		})
	}

	t.Run("from machine", func(t *testing.T) {
		test.That(t, fromMachine(), test.ShouldBeNil)

		events := auditEvents(t, logs, "file_copy", "start", "complete")
		test.That(t, events[0]["direction"], test.ShouldEqual, "from_machine")
		test.That(t, events[0]["target"], test.ShouldEqual, "/etc/hosts,/var/log")
		test.That(t, events[0]["allow_recursion"], test.ShouldEqual, true)
		test.That(t, events[1]["duration_s"], test.ShouldNotBeNil)
	})

	t.Run("from machine failure", func(t *testing.T) {
		svc.err = errAuditTest
		defer func() { svc.err = nil }()
		test.That(t, fromMachine(), test.ShouldBeError, errAuditTest)

		events := auditEvents(t, logs, "file_copy", "start", "fail")
		test.That(t, events[1]["error"], test.ShouldEqual, errAuditTest.Error())
	})

	t.Run("to machine failure to start", func(t *testing.T) {
		svc.err = errAuditTest
		defer func() { svc.err = nil }()
		err := server.CopyFilesToMachine(&auditStream[pb.CopyFilesToMachineRequest, pb.CopyFilesToMachineResponse]{
			ctx: auditCallerContext(),
			reqs: []*pb.CopyFilesToMachineRequest{{
				Request: &pb.CopyFilesToMachineRequest_Metadata{Metadata: &pb.CopyFilesToMachineRequestMetadata{
					Name:        name,
					Destination: "/tmp/dest",
					SourceType:  pb.CopyFilesSourceType_COPY_FILES_SOURCE_TYPE_SINGLE_FILE,
				}},
			}},
		})
		test.That(t, err, test.ShouldBeError, errAuditTest)

		events := auditEvents(t, logs, "file_copy", "start", "fail")
		test.That(t, events[0]["direction"], test.ShouldEqual, "to_machine")
		test.That(t, events[0]["target"], test.ShouldEqual, "/tmp/dest")
		test.That(t, events[1]["error"], test.ShouldEqual, errAuditTest.Error())
	})
}
