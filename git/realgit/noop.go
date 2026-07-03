package realgit

import (
	"os"
	"sync"
)

// NoopEditorArg is the sentinel first argument that turns any spr binary into a
// no-op editor. When git launches "<exe> _spr_noop_editor <file>", the binary
// exits 0 without touching the file.
//
// This replaces the previous "/usr/bin/true" no-op editor, which is an MSYS
// virtual path that git cannot spawn as a Win32 process on Windows (it fails
// with "cannot spawn /usr/bin/true"). Pointing git at a real executable we
// control - the same mechanism the reword/edit-sequence editors already use -
// works on every platform.
const NoopEditorArg = "_spr_noop_editor"

// HandleNoopEditor must be called at the very start of every spr main(). If the
// process was launched by git as the no-op editor, it exits immediately.
func HandleNoopEditor() {
	if len(os.Args) >= 2 && os.Args[1] == NoopEditorArg {
		os.Exit(0)
	}
}

var (
	noopEditorOnce sync.Once
	noopEditorVal  string
)

// noopEditor returns a git core.editor / sequence.editor command that does
// nothing, by invoking the running executable with the NoopEditorArg sentinel.
// The path is quoted to tolerate spaces; GitWithEditor normalizes backslashes
// to forward slashes so the value is safe for git's shell on Windows.
func noopEditor() string {
	noopEditorOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil || exe == "" {
			// Only reachable in unusual environments; matters solely if git
			// tries to spawn an editor.
			noopEditorVal = "true"
			return
		}
		noopEditorVal = "\"" + exe + "\" " + NoopEditorArg
	})
	return noopEditorVal
}
