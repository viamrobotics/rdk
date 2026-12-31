package packages

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
)

func regEntry(name, contents string) tarEntry {
	return tarEntry{tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(contents))}, contents}
}

func dirEntry(name string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755}}
}

func symlinkEntry(name, target string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}}
}

func hardlinkEntry(name, target string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target, Mode: 0o644}}
}

type tarEntry struct {
	header   tar.Header
	contents string
}

func writeTarGz(t *testing.T, entries []tarEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "package.tar.gz")
	f, err := os.Create(path)
	test.That(t, err, test.ShouldBeNil)
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	for _, entry := range entries {
		test.That(t, tw.WriteHeader(&entry.header), test.ShouldBeNil)
		_, err := tw.Write([]byte(entry.contents))
		test.That(t, err, test.ShouldBeNil)
	}
	test.That(t, tw.Close(), test.ShouldBeNil)
	test.That(t, gzw.Close(), test.ShouldBeNil)
	test.That(t, f.Close(), test.ShouldBeNil)
	return path
}

func TestUnpackFileRejectsUnsafeLinks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []tarEntry
		// Windows collapses "s/.." before following s, so these stay inside the package and may unpack.
		harmlessOnWindows bool
	}{
		{"repeated symlink", []tarEntry{symlinkEntry("a", "b"), symlinkEntry("a", "etc/victim")}, false},
		{"repeated symlink through an alias", []tarEntry{
			symlinkEntry("s", "."), symlinkEntry("a", "b"), symlinkEntry("s/a", "etc/victim"),
		}, false},
		{"file and symlink", []tarEntry{regEntry("a", "x"), symlinkEntry("a", "b")}, false},
		{"symlink and file", []tarEntry{symlinkEntry("a", "b"), regEntry("a", "x")}, false},
		{"hardlink over a file", []tarEntry{regEntry("a", "x"), regEntry("b", "y"), hardlinkEntry("a", "b")}, false},
		{"symlink chain resolves outside", []tarEntry{symlinkEntry("s", "."), symlinkEntry("model.bin", "s/../outside")}, true},
		{"chain completed by a later link", []tarEntry{symlinkEntry("model.bin", "s/../outside"), symlinkEntry("s", ".")}, true},
		{"symlink created outside", []tarEntry{
			symlinkEntry("s", "."), symlinkEntry("up", "s/.."), symlinkEntry("up/planted", "x"),
		}, true},
		{"symlink replaced outside", []tarEntry{
			symlinkEntry("s", "."), symlinkEntry("up", "s/.."), symlinkEntry("up/existing-link", "x"),
		}, true},
		{"hardlink from outside", []tarEntry{
			symlinkEntry("s", "."), symlinkEntry("up", "s/.."), hardlinkEntry("from-outside", "up/outside"),
		}, false},
		{"lexical symlink escape", []tarEntry{symlinkEntry("a", "../outside")}, false},
		{"lexical hardlink escape", []tarEntry{hardlinkEntry("a", "../outside")}, false},
		{"symlink chain dangles outside", []tarEntry{symlinkEntry("s", "."), symlinkEntry("a", "s/../missing")}, true},
		{"symlink created through an alias dangles outside", []tarEntry{
			dirEntry("d"), dirEntry("x/y"), symlinkEntry("x/y/alias", "../../d"), symlinkEntry("x/y/alias/l", "../../missing"),
		}, false},
		{"symlink created through an alias resolves outside", []tarEntry{
			dirEntry("d"), dirEntry("x/y"), symlinkEntry("x/y/alias", "../../d"), symlinkEntry("x/y/alias/l", "../../outside"),
		}, false},
		{"file name escape", []tarEntry{regEntry("../../../evil", "x")}, false},
		{"file through an escaping symlink", []tarEntry{
			symlinkEntry("s", "."), symlinkEntry("up", "s/.."), regEntry("up/planted", "x"),
		}, false},
		{"absolute symlink", []tarEntry{symlinkEntry("a", "/etc/passwd")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tarPath := writeTarGz(t, tc.entries)

			parent := t.TempDir()
			outside := filepath.Join(parent, "outside")
			existingLink := filepath.Join(parent, "existing-link")
			test.That(t, os.WriteFile(outside, []byte("x"), 0o600), test.ShouldBeNil)
			test.That(t, os.Symlink("original", existingLink), test.ShouldBeNil)

			// Relative link targets must never be resolved against the working directory.
			cwd := t.TempDir()
			t.Chdir(cwd)
			victim := filepath.Join(cwd, "etc", "victim")
			test.That(t, os.Mkdir(filepath.Dir(victim), 0o700), test.ShouldBeNil)
			test.That(t, os.WriteFile(victim, []byte("x"), 0o600), test.ShouldBeNil)

			dest := filepath.Join(parent, "dest")
			err := unpackFile(context.Background(), logging.NewTestLogger(t), tarPath, dest)
			if !tc.harmlessOnWindows || runtime.GOOS != "windows" {
				test.That(t, err, test.ShouldNotBeNil)
			}

			_, err = os.Lstat(filepath.Join(dest, "from-outside"))
			test.That(t, errors.Is(err, os.ErrNotExist), test.ShouldBeTrue)
			_, err = os.Stat(victim)
			test.That(t, err, test.ShouldBeNil)
			target, err := os.Readlink(existingLink)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, target, test.ShouldEqual, "original")
			siblings, err := os.ReadDir(parent)
			test.That(t, err, test.ShouldBeNil)
			names := make([]string, 0, len(siblings))
			for _, sibling := range siblings {
				names = append(names, sibling.Name())
			}
			test.That(t, names, test.ShouldResemble, []string{"dest", "existing-link", "outside"})
		})
	}
}

func TestUnpackFileAcceptsSafeArchives(t *testing.T) {
	tarPath := writeTarGz(t, []tarEntry{
		dirEntry("./"),
		dirEntry("bin/"),
		regEntry("bin/run", "old"),
		dirEntry("bin/"),
		regEntry("bin/run", "run"),
		symlinkEntry("lib/run", "bin"),
		symlinkEntry("current", "bin"),
		symlinkEntry("current", "bin"),
		symlinkEntry("dangling", "missing"),
		hardlinkEntry("run-hard", "bin/run"),
		hardlinkEntry("run-hard", "bin/run"),
		symlinkEntry("run-soft", "bin/run"),
		symlinkEntry("run-soft", "bin/run"),
		symlinkEntry("bin/self", "."),
		regEntry("node_modules/pkg/cli.js", "run"),
		symlinkEntry("node_modules/.bin/cli", "../pkg/cli.js"),
	})
	parent := t.TempDir()
	unpacked := filepath.Join(parent, "package.tmp")
	test.That(t, unpackFile(context.Background(), logging.NewTestLogger(t), tarPath, unpacked), test.ShouldBeNil)

	// installPackage renames the directory after unpacking, so links must survive that.
	dest := filepath.Join(parent, "package")
	test.That(t, os.Rename(unpacked, dest), test.ShouldBeNil)
	for _, name := range []string{
		"bin/run", "current/run", "run-hard", "run-soft", "bin/self/run", "node_modules/.bin/cli",
	} {
		contents, err := os.ReadFile(filepath.Join(dest, name))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(contents), test.ShouldEqual, "run")
	}
	for name, expected := range map[string]string{"dangling": "missing", "lib/run": "bin"} {
		target, err := os.Readlink(filepath.Join(dest, name))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, target, test.ShouldEqual, expected)
	}
}

func TestUnpackFileLinkToSelfLink(t *testing.T) {
	tarPath := writeTarGz(t, []tarEntry{dirEntry("d"), symlinkEntry("d/self", "."), symlinkEntry("a", "d/self")})
	err := unpackFile(context.Background(), logging.NewTestLogger(t), tarPath, t.TempDir())
	// os.Root panics on this on Windows, so there it may be rejected but must not crash.
	if runtime.GOOS != "windows" {
		test.That(t, err, test.ShouldBeNil)
	}
}

func TestUnpackFileLimits(t *testing.T) {
	origBytes, origEntries := maxUnpackedBytes, maxUnpackedEntries
	t.Cleanup(func() { maxUnpackedBytes, maxUnpackedEntries = origBytes, origEntries })
	maxUnpackedBytes, maxUnpackedEntries = 10, 3

	for _, tc := range []struct {
		name        string
		entries     []tarEntry
		expectedErr string
	}{
		{"at both limits", []tarEntry{regEntry("a", "12345"), regEntry("b", "12345"), dirEntry("c")}, ""},
		{"total bytes over", []tarEntry{regEntry("a", "12345"), regEntry("b", "123456")}, "unpacks to more than"},
		{"repeated file still counts", []tarEntry{regEntry("a", "123456"), regEntry("a", "123456")}, "unpacks to more than"},
		{"empty files over", []tarEntry{regEntry("a", ""), regEntry("b", ""), regEntry("c", ""), regEntry("d", "")}, "entries"},
		{"implied parents at limit", []tarEntry{regEntry("a/b/c", "")}, ""},
		{"implied parents over", []tarEntry{regEntry("a/b/c/d", "")}, "entries"},
		{"implied parents of links over", []tarEntry{symlinkEntry("a/b/c/d", "x")}, "entries"},
		{"shared parents count once", []tarEntry{dirEntry("a"), regEntry("a/b", ""), regEntry("a/c", "")}, ""},
		{"dirs and links over", []tarEntry{dirEntry("a"), symlinkEntry("b", "a"), dirEntry("c"), symlinkEntry("d", "a")}, "entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := unpackFile(context.Background(), logging.NewTestLogger(t), writeTarGz(t, tc.entries), t.TempDir())
			if tc.expectedErr == "" {
				test.That(t, err, test.ShouldBeNil)
				return
			}
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, tc.expectedErr)
		})
	}
}
