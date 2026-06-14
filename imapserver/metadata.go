package imapserver

// MetadataDepth is the GETMETADATA DEPTH option (RFC 5464 section 4.2.1).
//
// The three defined values are 0 (fetch only the named entries), 1 (also
// fetch one level of children), and infinity (fetch all descendants).
type MetadataDepth int

const (
	MetadataDepthZero     MetadataDepth = 0
	MetadataDepthOne      MetadataDepth = 1
	MetadataDepthInfinity MetadataDepth = -1
)

// GetMetadataOptions carries the options of a GETMETADATA command.
type GetMetadataOptions struct {
	// MaxSize, if non-nil, limits the value size returned per entry; entries
	// whose value exceeds MaxSize bytes are omitted from the response.
	MaxSize *uint32
	// Depth controls how many levels of the entry hierarchy are returned.
	Depth MetadataDepth
}

// GetMetadataData is a * METADATA response payload.
//
// A nil Entries[name] value means the entry is absent on the server.
// Values are binary-safe (raw bytes).
type GetMetadataData struct {
	Mailbox string
	Entries map[string]*[]byte
}

// SessionMetadata is an IMAP session that supports the METADATA extension
// (RFC 5464).
//
// When a session implements this interface the server advertises the METADATA
// and METADATA-SERVER capabilities and handles GETMETADATA/SETMETADATA.
type SessionMetadata interface {
	Session

	// GetMetadata returns the requested metadata entries for the given mailbox
	// (use "" for server-level metadata).  opts may be nil.
	GetMetadata(mailbox string, entries []string, opts *GetMetadataOptions) (*GetMetadataData, error)

	// SetMetadata sets metadata entries on the given mailbox (use "" for
	// server-level metadata).  A nil value removes the entry.
	SetMetadata(mailbox string, entries map[string]*[]byte) error
}
