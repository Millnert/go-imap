package imapserver

import (
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

// handleGetMetadata handles the GETMETADATA command (RFC 5464 section 4.2).
//
// RFC 5464 §5 specifies an options-FIRST grammar:
//
//	"GETMETADATA" [SP "(" option *(SP option) ")"] SP mailbox SP entries
//
// Standards-compliant clients (Thunderbird, Dovecot, mutt, ...) send
// e.g. "GETMETADATA (DEPTH 1) INBOX (/private/comment)".
//
// For backwards compatibility we ALSO accept the legacy mailbox-first order
// historically emitted by older go-imap clients:
//
//	"GETMETADATA" SP mailbox [SP "(" option *(SP option) ")"] SP entries
//
// The two orders are disambiguated by peeking the first token after
// "GETMETADATA SP": a "(" begins an options list (RFC order), anything else
// is the mailbox argument (legacy order).
//
//	option  = "MAXSIZE" SP number / "DEPTH" SP ("0" / "1" / "infinity")
//	entries = entry / "(" entry *(SP entry) ")"
//	entry   = astring
func (c *Conn) handleGetMetadata(dec *imapwire.Decoder) error {
	if !dec.ExpectSP() {
		return dec.Err()
	}

	opts := &GetMetadataOptions{}
	var (
		mailbox string
		entries []string
		err     error
	)

	// Peek: "(" => RFC options-first order; otherwise legacy mailbox-first.
	if dec.Special('(') {
		// RFC 5464 options-first order:
		//   "(" option *(SP option) ")" SP mailbox SP entries
		//
		// We've already consumed the leading "(".  Parse the option list,
		// then the mailbox, then a plain entries list (no option/entry
		// heuristic needed here).
		if err := parseMetadataOptionList(dec, opts); err != nil {
			return err
		}
		if !dec.ExpectSP() || !dec.ExpectMailbox(&mailbox) || !dec.ExpectSP() {
			return dec.Err()
		}
		entries, err = parseMetadataEntries(dec)
		if err != nil {
			return err
		}
	} else {
		// Legacy mailbox-first order:
		//   mailbox [SP "(" option *(SP option) ")"] SP entries
		if !dec.ExpectMailbox(&mailbox) || !dec.ExpectSP() {
			return dec.Err()
		}
		entries, err = c.parseLegacyMetadataTail(dec, opts)
		if err != nil {
			return err
		}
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

	data, err := session.GetMetadata(mailbox, entries, opts)
	if err != nil {
		return err
	}
	return c.writeMetadata(data)
}

// parseMetadataOptionList parses the body of an options list, assuming the
// opening "(" has already been consumed, up to and including the closing ")".
//
//	option *(SP option) ")"
//	option = "MAXSIZE" SP number / "DEPTH" SP ("0" / "1" / "infinity")
func parseMetadataOptionList(dec *imapwire.Decoder, opts *GetMetadataOptions) error {
	if dec.Special(')') {
		return nil // empty option list "()"
	}
	for {
		if err := parseMetadataOption(dec, opts); err != nil {
			return err
		}
		if dec.Special(')') {
			return nil
		}
		if !dec.ExpectSP() {
			return dec.Err()
		}
	}
}

// parseMetadataOption parses a single MAXSIZE/DEPTH option (or skips an unknown
// option name for forward compatibility — note: unknown options carrying a
// value argument cannot be reliably skipped, so this is best-effort).
func parseMetadataOption(dec *imapwire.Decoder, opts *GetMetadataOptions) error {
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
	return nil
}

// parseMetadataEntries parses an entries argument: either a parenthesized list
// "(" entry *(SP entry) ")" or a single bare astring entry.
func parseMetadataEntries(dec *imapwire.Decoder) ([]string, error) {
	var entries []string
	isList, err := dec.List(func() error {
		var name string
		if !dec.ExpectAString(&name) {
			return dec.Err()
		}
		entries = append(entries, name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !isList {
		var name string
		if !dec.ExpectAString(&name) {
			return nil, dec.Err()
		}
		entries = append(entries, name)
	}
	return entries, nil
}

// parseLegacyMetadataTail parses the tail of a legacy mailbox-first GETMETADATA,
// positioned after "mailbox SP":
//
//	["(" option *(SP option) ")" SP] entries
//
// Here a leading "(" is ambiguous (options list vs. entries list), so we use
// the first-token heuristic: if the parenthesized block's first token is a
// known option keyword (an atom MAXSIZE/DEPTH) it is the options list, else it
// is the entries list.
func (c *Conn) parseLegacyMetadataTail(dec *imapwire.Decoder, opts *GetMetadataOptions) ([]string, error) {
	var entries []string

	inOptions := false
	firstItem := true

	isList, err := dec.List(func() error {
		if firstItem {
			firstItem = false
			// Detect mode: option keywords (MAXSIZE/DEPTH) are atoms; entry
			// names may be quoted strings/literals (not atoms).  Atom()
			// consumes nothing on failure.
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
			return parseMetadataOption(dec, opts)
		}
		// Entries mode: read subsequent entry names.
		var name string
		if !dec.ExpectAString(&name) {
			return dec.Err()
		}
		entries = append(entries, name)
		return nil
	})
	if err != nil {
		return nil, err
	}

	if isList && inOptions {
		// We consumed an options list; now parse the entries that follow.
		if !dec.ExpectSP() {
			return nil, dec.Err()
		}
		tail, err := parseMetadataEntries(dec)
		if err != nil {
			return nil, err
		}
		entries = append(entries, tail...)
	} else if !isList {
		// No "(" at all: a single bare astring entry.
		var name string
		if !dec.ExpectAString(&name) {
			return nil, dec.Err()
		}
		entries = append(entries, name)
	}
	// If isList && !inOptions: entries were already collected in the callback.

	return entries, nil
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
