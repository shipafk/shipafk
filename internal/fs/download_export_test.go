package fs

// SetDownloadCap lowers the download size cap of d (2 GiB in production) so the cap tests
// need no 2 GiB of data. The cap applies to the announced size (fs.download.begin and a
// blob's size) AND to the bytes a download or blob channel actually streams.
func SetDownloadCap(d *Downloader, n int64) { d.max = n }
