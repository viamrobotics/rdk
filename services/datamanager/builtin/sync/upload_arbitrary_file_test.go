package sync

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.viam.com/test"
	goutils "go.viam.com/utils"

	"go.viam.com/rdk/data"
)

func TestInferTagsAndDatasetIDsFromFilename(t *testing.T) {
	t.Run("no tag/dataset segments", func(t *testing.T) {
		path := "/home/alice/.viam/capture/path/to/file/fooFile.bar"
		gotTags, gotDatasetIDs := inferTagsAndDatasetIDsFromPath(path)
		test.That(t, gotTags, test.ShouldBeNil)
		test.That(t, gotDatasetIDs, test.ShouldBeNil)
	})

	t.Run("only tag segments", func(t *testing.T) {
		path := "/home/alice/.viam/capture/tag=tag1/tag=tag2/path/to/file/foo.ex1"
		gotTags, gotDatasetIDs := inferTagsAndDatasetIDsFromPath(path)
		test.That(t, goutils.NewStringSet(gotTags...), test.ShouldResemble, goutils.NewStringSet("tag1", "tag2"))
		test.That(t, gotDatasetIDs, test.ShouldBeNil)
	})

	t.Run("tag and dataset segments", func(t *testing.T) {
		path := "/home/alice/.viam/capture/tag=tag1/tag=tag2/dataset=1023/tag=tagC/dataset=1024/path/to/file/foo.ex1"
		gotTags, gotDatasetIDs := inferTagsAndDatasetIDsFromPath(path)
		test.That(t, goutils.NewStringSet(gotTags...), test.ShouldResemble, goutils.NewStringSet("tag1", "tag2", "tagC"))
		test.That(t, goutils.NewStringSet(gotDatasetIDs...), test.ShouldResemble, goutils.NewStringSet("1023", "1024"))
	})

	t.Run("ignores base filename", func(t *testing.T) {
		path := "/home/alice/.viam/capture/tag=tag1/dataset=ds1/tag=tag2/path/to/file/tag=tag3.jpg"
		gotTags, gotDatasetIDs := inferTagsAndDatasetIDsFromPath(path)
		test.That(t, goutils.NewStringSet(gotTags...), test.ShouldResemble, goutils.NewStringSet("tag1", "tag2"))
		test.That(t, goutils.NewStringSet(gotDatasetIDs...), test.ShouldResemble, goutils.NewStringSet("ds1"))
	})

	t.Run("windows style separators", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("windows-style paths are only meaningful on Windows")
		}
		path := `C:\Users\alice\.viam\capture\tag=tag1\dataset=1023\path\to\file\foo.ex1`
		gotTags, gotDatasetIDs := inferTagsAndDatasetIDsFromPath(path)
		test.That(t, goutils.NewStringSet(gotTags...), test.ShouldResemble, goutils.NewStringSet("tag1"))
		test.That(t, goutils.NewStringSet(gotDatasetIDs...), test.ShouldResemble, goutils.NewStringSet("1023"))
	})
}

func TestCaptureClockStateIsNotSynced(t *testing.T) {
	dir := t.TempDir()
	readyToSync := func(name string) bool {
		path := filepath.Join(dir, name)
		test.That(t, os.WriteFile(path, []byte("contents"), 0o600), test.ShouldBeNil)
		info, err := os.Stat(path)
		test.That(t, err, test.ShouldBeNil)
		return readyToSyncFile(time.Hour, path, info, 10000, newFileTracker())
	}

	test.That(t, readyToSync("notes.txt"), test.ShouldBeTrue)
	test.That(t, readyToSync(data.CaptureClockStateFile), test.ShouldBeFalse)
	// The file a new state is written to before it replaces the old one.
	test.That(t, readyToSync(data.CaptureClockStateFile+".tmp"), test.ShouldBeFalse)
}
