package env

// Document is one env file as it is on disk: its parts in order, so that a change of one
// value leaves every other byte as it was.
type Document struct{}

// Entry is one key of an env file.
type Entry struct {
	Key, Value, Comment string
	// Flagged marks a line that needs a look: one that cannot be read, or an earlier one of
	// a key that is set twice.
	Flagged bool
}

// Parse reads the content of an env file. Its error never quotes the content.
func Parse(data []byte) (*Document, error) { return nil, errNotBuilt }

// Entries returns the entries in the order of the file.
func (d *Document) Entries() []Entry { return nil }

// Set gives key the value value; a new key goes to the end.
func (d *Document) Set(key, value string) error { return errNotBuilt }

// Unset removes key.
func (d *Document) Unset(key string) error { return errNotBuilt }

// Encode returns the file. It is nil while there is no parser.
func (d *Document) Encode() []byte { return nil }
