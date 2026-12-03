package imapserver_test

import (
	"errors"
	"net"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

const (
	readOnlyTestUsername = "readonly-user"
	readOnlyTestPassword = "readonly-pass"
	readOnlyTestMessage  = "Subject: ro\r\nMessage-Id: <ro@example.test>\r\n\r\nbody\r\n"
)

// newReadOnlyClientServerPair builds an imapmemserver-backed server that
// advertises IMAP4rev2 (which implies MOVE and UNSELECT) and returns a
// logged-in client. INBOX holds two messages; "Archive" is an empty mailbox.
func newReadOnlyClientServerPair(t *testing.T) (*imapclient.Client, func()) {
	t.Helper()

	u := imapmemserver.NewUser(readOnlyTestUsername, readOnlyTestPassword)
	u.Create("INBOX", nil)
	u.Create("Archive", nil)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return imapmemserver.NewUserSession(u), nil, nil
		},
		InsecureAuth: true,
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
			imap.CapIMAP4rev2: {},
		},
	})

	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen() = %v", err)
	}
	go func() { _ = srv.Serve(ln) }()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() = %v", err)
	}
	c := imapclient.New(conn, nil)
	if err := c.Login(readOnlyTestUsername, readOnlyTestPassword).Wait(); err != nil {
		t.Fatalf("Login() = %v", err)
	}
	for i := 0; i < 2; i++ {
		cmd := c.Append("INBOX", int64(len(readOnlyTestMessage)), nil)
		if _, err := cmd.Write([]byte(readOnlyTestMessage)); err != nil {
			t.Fatalf("Append write = %v", err)
		}
		if err := cmd.Close(); err != nil {
			t.Fatalf("Append close = %v", err)
		}
		if _, err := cmd.Wait(); err != nil {
			t.Fatalf("Append wait = %v", err)
		}
	}
	return c, func() {
		c.Close()
		srv.Close()
	}
}

// wantReadOnlyNO asserts err is the tagged "NO [READ-ONLY]" status response.
func wantReadOnlyNO(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s after EXAMINE: got OK, want NO [READ-ONLY]", what)
	}
	var imapErr *imap.Error
	if !errors.As(err, &imapErr) {
		t.Fatalf("%s after EXAMINE: err = %v (%T), want *imap.Error", what, err, err)
	}
	if imapErr.Type != imap.StatusResponseTypeNo {
		t.Errorf("%s after EXAMINE: status = %v, want NO", what, imapErr.Type)
	}
	if imapErr.Code != "READ-ONLY" {
		t.Errorf("%s after EXAMINE: code = %q, want READ-ONLY", what, imapErr.Code)
	}
}

// TestExamineRejectsMutations: after EXAMINE, STORE/EXPUNGE/UID EXPUNGE/MOVE
// get NO [READ-ONLY]; COPY from the read-only mailbox still works; CLOSE
// succeeds but does NOT expunge a message that already carries \Deleted; and
// a read-write SELECT afterwards makes the same mutations succeed.
func TestExamineRejectsMutations(t *testing.T) {
	c, done := newReadOnlyClientServerPair(t)
	defer done()

	deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}

	// Read-write SELECT: flag message 1 \Deleted, then UNSELECT (no expunge).
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT = %v", err)
	}
	if err := c.Store(imap.SeqSetNum(1), deleted, nil).Close(); err != nil {
		t.Fatalf("STORE in read-write mailbox = %v", err)
	}
	if err := c.Unselect().Wait(); err != nil {
		t.Fatalf("UNSELECT = %v", err)
	}

	// EXAMINE.
	data, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		t.Fatalf("EXAMINE = %v", err)
	}
	if data.NumMessages != 2 {
		t.Fatalf("EXAMINE NumMessages = %d, want 2", data.NumMessages)
	}

	wantReadOnlyNO(t, "STORE", c.Store(imap.SeqSetNum(2), deleted, nil).Close())
	wantReadOnlyNO(t, "UID STORE", c.Store(imap.UIDSetNum(2), deleted, nil).Close())

	seqNums, err := c.Expunge().Collect()
	wantReadOnlyNO(t, "EXPUNGE", err)
	if len(seqNums) != 0 {
		t.Errorf("EXPUNGE after EXAMINE expunged %v, want nothing", seqNums)
	}
	_, err = c.UIDExpunge(imap.UIDSetNum(1)).Collect()
	wantReadOnlyNO(t, "UID EXPUNGE", err)

	_, err = c.Move(imap.SeqSetNum(2), "Archive").Wait()
	wantReadOnlyNO(t, "MOVE", err)
	_, err = c.Move(imap.UIDSetNum(2), "Archive").Wait()
	wantReadOnlyNO(t, "UID MOVE", err)

	// COPY from a read-only mailbox is allowed (it mutates only the destination).
	if _, err := c.Copy(imap.SeqSetNum(2), "Archive").Wait(); err != nil {
		t.Fatalf("COPY after EXAMINE = %v, want OK", err)
	}

	// CLOSE succeeds and must NOT expunge message 1 (\Deleted).
	if err := c.UnselectAndExpunge().Wait(); err != nil {
		t.Fatalf("CLOSE after EXAMINE = %v, want OK", err)
	}
	data, err = c.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatalf("SELECT after CLOSE = %v", err)
	}
	if data.NumMessages != 2 {
		t.Fatalf("after EXAMINE+CLOSE NumMessages = %d, want 2 (read-only CLOSE must not expunge)", data.NumMessages)
	}

	// Positive control: read-write SELECT permits STORE, and CLOSE expunges.
	// Message 1 is un-deleted first so that exactly one message is expunged:
	// imapmemserver's multi-message expunge currently panics (it queues
	// unadjusted sequence numbers), which is unrelated to read-only handling.
	undeleted := &imap.StoreFlags{Op: imap.StoreFlagsDel, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := c.Store(imap.SeqSetNum(1), undeleted, nil).Close(); err != nil {
		t.Fatalf("STORE -FLAGS after read-write SELECT = %v, want OK", err)
	}
	if err := c.Store(imap.SeqSetNum(2), deleted, nil).Close(); err != nil {
		t.Fatalf("STORE after read-write SELECT = %v, want OK", err)
	}
	if err := c.UnselectAndExpunge().Wait(); err != nil {
		t.Fatalf("CLOSE after read-write SELECT = %v", err)
	}
	data, err = c.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatalf("final SELECT = %v", err)
	}
	if data.NumMessages != 1 {
		t.Errorf("after read-write CLOSE NumMessages = %d, want 1", data.NumMessages)
	}
	data, err = c.Select("Archive", nil).Wait()
	if err != nil {
		t.Fatalf("SELECT Archive = %v", err)
	}
	if data.NumMessages != 1 {
		t.Errorf("Archive NumMessages = %d, want 1 (the COPY from the read-only mailbox)", data.NumMessages)
	}
}

// TestSelectAfterExamineClearsReadOnly: re-selecting read-write on the same
// connection (which implicitly unselects) must drop the read-only mode.
func TestSelectAfterExamineClearsReadOnly(t *testing.T) {
	c, done := newReadOnlyClientServerPair(t)
	defer done()

	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatalf("EXAMINE = %v", err)
	}
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT = %v", err)
	}
	flagged := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagFlagged}}
	if err := c.Store(imap.SeqSetNum(1), flagged, nil).Close(); err != nil {
		t.Fatalf("STORE after EXAMINE->SELECT = %v, want OK", err)
	}
}
