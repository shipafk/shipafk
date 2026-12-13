package fs

// SetFault installs the test-only fault seam on w (MINOR: never reachable from production
// code). The writer calls hook with the name of each step below before the step takes
// effect; a non-nil error makes that step fail with that error.
//
// Saves (fs.write, inline content or an {upload} commit), on every save:
//
//	"temp-create" create the temporary file in the target's folder
//	"temp-write"  write the bytes into it
//	"temp-sync"   fsync it
//	"temp-chmod"  set its mode bits (every save over an existing file)
//	"rename"      rename it over the target
//	"dir-sync"    fsync the folder (where the OS allows; after the rename)
//
// Deletes (fs.delete, the move into <data>/trash/<project_id>/):
//
//	"trash-rename" the rename into the trash; an error wrapping syscall.EXDEV must make the
//	               writer fall back to copy then remove
//	"trash-copy"   before each regular file is copied by that fallback
func SetFault(w *Writer, hook func(step string) error) { w.fault = hook }
