package imapserver

import (
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

func (c *Conn) handleGetQuota(dec *imapwire.Decoder) error {
	var root string
	if !dec.ExpectSP() || !dec.ExpectAString(&root) || !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}

	session, ok := c.session.(SessionQuota)
	if !ok {
		return newClientBugError("QUOTA extension is not supported")
	}

	data, err := session.GetQuota(root)
	if err != nil {
		return err
	}

	return c.writeQuota(data)
}

func (c *Conn) handleGetQuotaRoot(dec *imapwire.Decoder) error {
	var mailbox string
	if !dec.ExpectSP() || !dec.ExpectMailbox(&mailbox) || !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}

	session, ok := c.session.(SessionQuota)
	if !ok {
		return newClientBugError("QUOTA extension is not supported")
	}

	roots, quotas, err := session.GetQuotaRoot(mailbox)
	if err != nil {
		return err
	}

	if err := c.writeQuotaRoot(mailbox, roots); err != nil {
		return err
	}
	for _, qd := range quotas {
		if err := c.writeQuota(qd); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conn) handleSetQuota(dec *imapwire.Decoder) error {
	var root string
	if !dec.ExpectSP() || !dec.ExpectAString(&root) || !dec.ExpectSP() {
		return dec.Err()
	}

	limits := make(map[imap.QuotaResourceType]int64)
	err := dec.ExpectList(func() error {
		var name string
		var limit int64
		if !dec.ExpectAtom(&name) || !dec.ExpectSP() || !dec.ExpectNumber64(&limit) {
			return dec.Err()
		}
		// RFC 9208 §7: resource names are case-insensitive; normalize to the
		// canonical upper-case form so e.g. "storage" maps to STORAGE.
		limits[imap.QuotaResourceType(strings.ToUpper(name))] = limit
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

	session, ok := c.session.(SessionSetQuota)
	if !ok {
		return newClientBugError("SETQUOTA is not supported")
	}

	if err := session.SetQuota(root, limits); err != nil {
		return err
	}

	// Emit the updated * QUOTA response (re-fetch so the response reflects
	// actual server state after the set, not just the limits we sent).
	data, err := session.GetQuota(root)
	if err != nil {
		return err
	}
	return c.writeQuota(data)
}

// writeQuota emits a "* QUOTA <root> (<res> <usage> <limit> ...)" untagged response.
// Wire format per RFC 9208 section 3.1:
//
//	"*" SP "QUOTA" SP astring SP "(" *(resource-name SP number SP number) ")"
func (c *Conn) writeQuota(data *QuotaData) error {
	enc := newResponseEncoder(c)
	defer enc.end()

	enc.Atom("*").SP().Atom("QUOTA").SP().String(data.Root).SP().Special('(')
	first := true
	for resType, res := range data.Resources {
		if !first {
			enc.SP()
		}
		enc.Atom(string(resType)).SP().Number64(res.Usage).SP().Number64(res.Limit)
		first = false
	}
	enc.Special(')')
	return enc.CRLF()
}

// writeQuotaRoot emits a "* QUOTAROOT <mailbox> [<root> ...]" untagged response.
// Wire format per RFC 9208 section 3.2:
//
//	"*" SP "QUOTAROOT" SP mailbox *(SP astring)
func (c *Conn) writeQuotaRoot(mailbox string, roots []string) error {
	enc := newResponseEncoder(c)
	defer enc.end()

	enc.Atom("*").SP().Atom("QUOTAROOT").SP().Mailbox(mailbox)
	for _, root := range roots {
		enc.SP().String(root)
	}
	return enc.CRLF()
}
