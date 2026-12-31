package shell

import (
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	pb "go.viam.com/api/service/shell/v1"
	"go.viam.com/test"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// fixedReplyShellServer answers every CopyFilesFromMachine with the same files, regardless
// of which paths were requested.
type fixedReplyShellServer struct {
	pb.UnimplementedShellServiceServer
	files []*pb.FileData
}

func (s *fixedReplyShellServer) CopyFilesFromMachine(srv pb.ShellService_CopyFilesFromMachineServer) error {
	if _, err := srv.Recv(); err != nil {
		return err
	}
	if err := srv.Send(&pb.CopyFilesFromMachineResponse{
		Response: &pb.CopyFilesFromMachineResponse_Metadata{
			Metadata: &pb.CopyFilesFromMachineResponseMetadata{SourceType: CopyFilesSourceTypeSingleFile.ToProto()},
		},
	}); err != nil {
		return err
	}
	for _, file := range s.files {
		// The end of the file is sent separately so that the client is still being sent
		// data when it rejects the file.
		for _, data := range []*pb.FileData{file, {Eof: true}} {
			if err := srv.Send(&pb.CopyFilesFromMachineResponse{
				Response: &pb.CopyFilesFromMachineResponse_FileData{FileData: data},
			}); err != nil {
				return err
			}
		}
		if _, err := srv.Recv(); err != nil {
			return err
		}
	}
	return nil
}

func copyFromFixedReply(t *testing.T, requested, destination string, preserve bool, files ...*pb.FileData) error {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterShellServiceServer(server, &fixedReplyShellServer{files: files})
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		test.That(t, <-serveDone, test.ShouldBeNil)
	}()

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}))
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		test.That(t, conn.Close(), test.ShouldBeNil)
	}()

	factory, err := NewLocalFileCopyFactory(destination, preserve, false)
	test.That(t, err, test.ShouldBeNil)
	svc := &client{name: "shell", client: pb.NewShellServiceClient(conn)}
	return svc.CopyFilesFromMachine(context.Background(), []string{requested}, false, preserve, factory, nil)
}

func TestCopyFromUntrustedMachine(t *testing.T) {
	// ~/ cannot be checked against returned names, which leaves only the path checks.
	const unchecked = "~/"

	for _, tc := range []struct {
		name        string
		requested   string
		destination string
		sent        string
		errContains string
		written     string
	}{
		{"traversal into existing dir", unchecked, "work/dl", "../../.ssh/authorized_keys", "unsafe file name", ""},
		{"traversal with renamed file", unchecked, "log.txt", "../../.ssh/authorized_keys", "unsafe file name", ""},
		{"inner traversal with renamed file", unchecked, "log.txt", "x/../.zshrc", "unsafe file name", ""},
		{"traversal below requested name", "/logs/app.log", "work/dl", "app.log/../../../.zshrc", "unsafe file name", ""},
		{"leading separator stays in destination", "/", "work/dl", "/etc/hosts", "", "work/dl/etc/hosts"},
		{"dots within a name", "/logs/a..b", "work/dl", "a..b", "", "work/dl/a..b"},
		{"unrequested name", "/logs/app.log", ".", ".zshrc", "not requested", ""},
		{"unrequested absolute name", "/logs/app.log", ".", "/.zshrc", "not requested", ""},
		{"requested absolute path", "/logs/app.log", "work/dl", "app.log", "", "work/dl/app.log"},
		{"requested file renamed", "/logs/app.log", "log.txt", "app.log", "", "log.txt"},
		{"file within requested directory", "/logs", "work/dl", "logs/app.log", "", "work/dl/logs/app.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			keys := filepath.Join(home, ".ssh", "authorized_keys")
			test.That(t, os.MkdirAll(filepath.Join(home, "work", "dl"), 0o750), test.ShouldBeNil)
			test.That(t, os.MkdirAll(filepath.Dir(keys), 0o700), test.ShouldBeNil)
			test.That(t, os.WriteFile(keys, []byte("original"), 0o600), test.ShouldBeNil)

			mode := uint32(0o600)
			err := copyFromFixedReply(t, tc.requested, filepath.Join(home, tc.destination), false,
				&pb.FileData{Name: tc.sent, Mode: &mode, Data: []byte("sent")})
			if tc.errContains == "" {
				test.That(t, err, test.ShouldBeNil)
			} else {
				test.That(t, err, test.ShouldNotBeNil)
				test.That(t, err.Error(), test.ShouldContainSubstring, tc.errContains)
			}

			contents := map[string]string{}
			test.That(t, filepath.WalkDir(home, func(p string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				rel, err := filepath.Rel(home, p)
				contents[filepath.ToSlash(rel)] = string(data)
				return err
			}), test.ShouldBeNil)
			expected := map[string]string{".ssh/authorized_keys": "original"}
			if tc.written != "" {
				expected[tc.written] = "sent"
			}
			test.That(t, contents, test.ShouldResemble, expected)
		})
	}
}

func TestCopyDropsSpecialModeBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows does not support unix mode bits")
	}
	for _, isDir := range []bool{false, true} {
		dir := t.TempDir()
		mode := uint32(0o755 | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		file := &pb.FileData{Name: "tool", Mode: &mode, IsDir: isDir}
		reader := newShellRPCFileReadCopier(
			&inMemoryRPCCopyReader{fileDatas: []*pb.FileData{file, {Eof: true}}},
			&localFileCopier{dst: dir, preserve: true},
		)
		if isDir {
			file.Eof = true
			reader = newShellRPCFileReadCopier(
				&inMemoryRPCCopyReader{fileDatas: []*pb.FileData{file}},
				&localFileCopier{dst: dir, preserve: true},
			)
		}
		test.That(t, reader.ReadAll(context.Background()), test.ShouldBeNil)

		info, err := os.Stat(filepath.Join(dir, "tool"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, info.Mode()&^fs.ModeDir, test.ShouldEqual, fs.FileMode(0o755))
	}
}

func TestCopyEndsWhileReceivingData(t *testing.T) {
	// A directory is done being copied without reading any data.
	reader := newShellRPCFileReadCopier(
		&inMemoryRPCCopyReader{fileDatas: []*pb.FileData{
			{Name: "dir", IsDir: true, Data: []byte("a")},
			{Data: []byte("b")},
			{Eof: true},
		}},
		&localFileCopier{dst: t.TempDir()},
	)
	err := reader.ReadAll(context.Background())
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "before all of its data was received")
}

func TestRequestedNames(t *testing.T) {
	for _, tc := range []struct {
		path     string
		expected []string
	}{
		{"app.log", []string{"app.log", "app.log"}},
		{"/var/log/", []string{"log", "log"}},
		{"~/app.log", []string{"app.log", "app.log"}},
		{ViamHomePrefix + "/app.log", []string{"app.log", "app.log"}},
		{`C:\logs\app.log`, []string{`C:\logs\app.log`, "app.log"}},
		{`foo\bar`, []string{`foo\bar`, "bar"}},
		{"", nil},
		{"/", nil},
		{"~/", nil},
		{"~//", nil},
		{"~", []string{"~", "~"}},
		{ViamHomePrefix, nil},
		{ViamHomePrefix + "/", nil},
		{".", nil},
		{"/a/..", nil},
		{`C:\`, nil},
	} {
		t.Run(tc.path, func(t *testing.T) {
			test.That(t, requestedNames(tc.path), test.ShouldResemble, tc.expected)
		})
	}
}
