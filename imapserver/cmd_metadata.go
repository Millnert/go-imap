package imapserver

import (
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

// handleGetMetadata handles the GETMETADATA command (RFC 5464 section 4.2).
//
// The go-imap v2 client encodes the command as:
//
//	"GETMETADATA" SP mailbox [SP "(" option *(SP option) ")"] SP entries
//
// where options come AFTER the mailbox (mailbox-first order).
// RFC 5464 puts options before the mailbox, but we follow the client's
// actual wire encoding.
//
//	option  = "MAXSIZE" SP number / "DEPTH" SP ("0" / "1" / "infinity")
//	entries = entry / "(" entry *(SP entry) ")"
//	entry   = astring
func (c *Conn) handleGetMetadata(dec *imapwire.Decoder) error {
	// 1. Parse mandatory mailbox argument.
	var mailbox string
	if !dec.ExpectSP() || !dec.ExpectMailbox(&mailbox) || !dec.ExpectSP() {
		return dec.Err()
	}

	opts := &GetMetadataOptions{}
	var entries []string

	// 2. Determine whether the next token is an options list or an entries list.
	//    Both may start with "(", so we use a flag tracked inside the List
	//    callback.  On the first callback invocation we peek at the first atom:
	//    if it is a known option keyword (MAXSIZE/DEPTH) we treat the whole
	//    parenthesized block as options; otherwise we treat it as entries.
	inOptions := false
	firstItem := true

	isList, err := dec.List(func() error {
		if firstItem {
			firstItem = false
			// Detect mode: try to read an atom.  Option keywords (MAXSIZE,
			// DEPTH) are always atoms.  Entry names may be quoted strings
			// (e.g. "/private/comment"), which are NOT atoms.  If Atom()
			// returns false it consumed nothing, so we fall through to the
			// entries-mode branch below.
			var tok string
			if dec.Atom(&tok) {
				switch strings.ToUpper(tok) {
				case "MAXSIZE":
					inOptions = true
					if !dec.ExpectSP() {
						return dec.Err()
					}
					var n uint32
					if !dec.ExpectNumber(&n) {
						return dec.Err()
					}
					opts.MaxSize = &n
				case "DEPTH":
					inOptions = true
					if !dec.ExpectSP() {
						return dec.Err()
					}
					var depthStr string
					if !dec.ExpectAtom(&depthStr) {
						return dec.Err()
					}
					if err := parseDepth(depthStr, opts); err != nil {
						return err
					}
				default:
					// Atom that is not an option keyword → it is an entry name.
					// (Entry names starting with a letter rather than "/" are
					// valid astrings.)
					entries = append(entries, tok)
				}
				return nil
			}
			// Atom() returned false: entry name is a quoted string or literal.
			var name string
			if !dec.ExpectAString(&name) {
				return dec.Err()
			}
			entries = append(entries, name)
			return nil
		} else if inOptions {
			// Additional option in the options list.
			var optName string
			if !dec.ExpectAtom(&optName) {
				return dec.Err()
			}
			switch strings.ToUpper(optName) {
			case "MAXSIZE":
				if !dec.ExpectSP() {
					return dec.Err()
				}
				var n uint32
				if !dec.ExpectNumber(&n) {
					return dec.Err()
				}
				opts.MaxSize = &n
			case "DEPTH":
				if !dec.ExpectSP() {
					return dec.Err()
				}
				var depthStr string
				if !dec.ExpectAtom(&depthStr) {
					return dec.Err()
				}
				if err := parseDepth(depthStr, opts); err != nil {
					return err
				}
			default:
				// Unknown option: parse-and-ignore for forward compatibility.
			}
		} else {
			// Entries mode: read subsequent entry names.
			var name string
			if !dec.ExpectAString(&name) {
				return dec.Err()
			}
			entries = append(entries, name)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if isList && inOptions {
		// We consumed an options list; now parse the entries that follow.
		if !dec.ExpectSP() {
			return dec.Err()
		}
		isList2, err2 := dec.List(func() error {
			var name string
			if !dec.ExpectAString(&name) {
				return dec.Err()
			}
			entries = append(entries, name)
			return nil
		})
		if err2 != nil {
			return err2
		}
		if !isList2 {
			// Single astring entry
			var name string
			if !dec.ExpectAString(&name) {
				return dec.Err()
			}
			entries = append(entries, name)
		}
	} else if !isList {
		// No "(" at all: a single astring entry.
		var name string
		if !dec.ExpectAString(&name) {
			return dec.Err()
		}
		entries = append(entries, name)
	}
	// If isList && !inOptions: entries were already collected inside the callback.

	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}
	session, ok := c.session.(SessionMetadata)
	if !ok {
		return newClientBugError("METADATA extension is not supported")
	}

	data, err := session.GetMetadata(mailbox, entries, opts)
	if err != nil {
		return err
	}
	return c.writeMetadata(data)
}

// parseDepth parses a DEPTH option value string into opts.
func parseDepth(s string, opts *GetMetadataOptions) error {
	switch strings.ToLower(s) {
	case "0":
		opts.Depth = MetadataDepthZero
	case "1":
		opts.Depth = MetadataDepthOne
	case "infinity":
		opts.Depth = MetadataDepthInfinity
	default:
		return newClientBugError("GETMETADATA DEPTH: must be 0, 1, or infinity")
	}
	return nil
}

// handleSetMetadata handles the SETMETADATA command (RFC 5464 section 4.3).
//
// Wire grammar:
//
//	setmetadata = "SETMETADATA" SP mailbox SP
//	              "(" entry value *(SP entry SP value) ")"
//	value       = nstring / literal8
//
// A NIL value removes the entry.
func (c *Conn) handleSetMetadata(dec *imapwire.Decoder) error {
	var mailbox string
	if !dec.ExpectSP() || !dec.ExpectMailbox(&mailbox) || !dec.ExpectSP() {
		return dec.Err()
	}

	entries := make(map[string]*[]byte)
	err := dec.ExpectList(func() error {
		// entry name
		var name string
		if !dec.ExpectAString(&name) || !dec.ExpectSP() {
			return dec.Err()
		}

		// value: nstring (NIL | quoted | literal)
		//
		// We try String (quoted/literal) first; if that doesn't match we
		// check for NIL atom.  This mirrors how imapclient/metadata.go
		// reads the same value field in readMetadataResp.
		var s string
		if dec.String(&s) {
			b := []byte(s)
			entries[name] = &b
		} else {
			// Must be NIL
			if !dec.ExpectNIL() {
				return dec.Err()
			}
			entries[name] = nil
		}
		return nil
	})
	if err != nil {
		return err
	}

	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}
	session, ok := c.session.(SessionMetadata)
	if !ok {
		return newClientBugError("METADATA extension is not supported")
	}

	return session.SetMetadata(mailbox, entries)
}

// writeMetadata emits a "* METADATA <mailbox> (<entry> <value> ...)"
// untagged response per RFC 5464 section 4.4.1.
//
// A nil value is written as NIL (absent entry).
func (c *Conn) writeMetadata(data *GetMetadataData) error {
	enc := newResponseEncoder(c)
	defer enc.end()

	enc.Atom("*").SP().Atom("METADATA").SP().Mailbox(data.Mailbox).SP().Special('(')
	first := true
	for name, value := range data.Entries {
		if !first {
			enc.SP()
		}
		enc.String(name).SP()
		if value == nil {
			enc.NIL()
		} else {
			enc.String(string(*value))
		}
		first = false
	}
	enc.Special(')')
	return enc.CRLF()
}
