package fs

// SetUploadCap lowers the fs.upload.begin size cap of u (2 GiB in production) so the cap
// tests need no 2 GiB of data. The cap applies to the announced size AND to the bytes
// actually written to the staging file.
//
// The uploader reports its steps through the Writer's fault seam (SetFault), with these
// names, before each step takes effect:
//
//	"upload-write" append one chunk to the staging file
//	"upload-sync"  fsync the staging file after that chunk; credit for the chunk's bytes
//	               is returned (the next channel Read) only after this step succeeded
func SetUploadCap(u *Uploader, n int64) { u.max = n }
