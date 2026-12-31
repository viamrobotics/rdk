package shell

import (
	"context"
	"fmt"
	"path"
	"strings"

	"go.viam.com/utils"
)

// A requestedNamesCopier only forwards files whose top-level name matches one of the paths
// requested from a machine. Without it, a compromised machine asked for app.log could answer
// with .zshrc, which is a legal name inside of a destination like the home directory.
type requestedNamesCopier struct {
	FileCopier
	names map[string]struct{}
}

// newRequestedNamesCopier wraps copier with a check that received files were requested by paths.
//
// TODO: copies where any path has a name only the machine can determine are not checked, so
// the machine may still choose any name within the destination for them. See requestedNames
// for which paths those are.
func newRequestedNamesCopier(copier FileCopier, paths []string) FileCopier {
	names := map[string]struct{}{}
	for _, p := range paths {
		pathNames := requestedNames(p)
		if len(pathNames) == 0 {
			return copier
		}
		for _, name := range pathNames {
			names[name] = struct{}{}
		}
	}
	return &requestedNamesCopier{FileCopier: copier, names: names}
}

func (copier *requestedNamesCopier) Copy(ctx context.Context, file File) error {
	topLevel, _, _ := strings.Cut(file.RelativeName, "/")
	if _, ok := copier.names[topLevel]; !ok {
		utils.UncheckedError(file.Data.Close())
		return fmt.Errorf("machine sent file %q which was not requested", file.RelativeName)
	}
	return copier.FileCopier.Copy(ctx, file)
}

// requestedNames returns the top-level names a machine may use when sending back the file or
// directory at p. It returns nothing if the name depends on the machine:
//   - ~/ and $VIAM_HOME, which expand to directories we do not know the names of
//   - paths ending in . or .., which may resolve against the machine's working directory
//   - filesystem and drive roots, which have no name
func requestedNames(p string) []string {
	// A bare ~ is not expanded by the machine, so it is an ordinary name.
	if cleaned := path.Clean(p); cleaned == ViamHomePrefix || (cleaned == "~" && p != "~") {
		return nil
	}

	// The machine's OS is unknown and \ is a separator on Windows but a regular character
	// elsewhere, so accept the name either would produce.
	unixName := path.Base(p)
	windowsName := path.Base(strings.ReplaceAll(p, `\`, "/"))
	for _, name := range []string{unixName, windowsName} {
		if name == "." || name == ".." || name == "/" {
			return nil
		}
	}
	if len(windowsName) >= 2 && windowsName[1] == ':' {
		return nil
	}
	return []string{unixName, windowsName}
}
