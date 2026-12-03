package imapserver_test

import (
	"errors"
	"net"
	"sync/atomic"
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
	return newReadOnlyClientServerPairOpts(t, nil, nil)
}

// newReadOnlyClientServerPairOpts is newReadOnlyClientServerPair with client
// options (e.g. a UnilateralDataHandler to observe untagged responses) and an
// optional wrapper around the server-side session.
func newReadOnlyClientServerPairOpts(t *testing.T, opts *imapclient.Options, wrap func(*imapmemserver.UserSession) imapserver.Session) (*imapclient.Client, func()) {
	t.Helper()

	u := imapmemserver.NewUser(readOnlyTestUsername, readOnlyTestPassword)
	u.Create("INBOX", nil)
	u.Create("Archive", nil)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			sess := imapmemserver.NewUserSession(u)
			if wrap != nil {
				return wrap(sess), nil, nil
			}
			return sess, nil, nil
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
	c := imapclient.New(conn, opts)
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
	// Message 1 still carries \Deleted; flag message 2 too so CLOSE expunges
	// BOTH (a multi-message expunge).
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
	if data.NumMessages != 0 {
		t.Errorf("after read-write CLOSE NumMessages = %d, want 0", data.NumMessages)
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

// TestExamineUnselectSelectStore: EXAMINE, UNSELECT, then a read-write SELECT
// of the same mailbox must clear the read-only mode, so STORE works.
func TestExamineUnselectSelectStore(t *testing.T) {
	c, done := newReadOnlyClientServerPair(t)
	defer done()

	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatalf("EXAMINE = %v", err)
	}
	if err := c.Unselect().Wait(); err != nil {
		t.Fatalf("UNSELECT = %v", err)
	}
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT = %v", err)
	}
	flagged := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagFlagged}}
	if err := c.Store(imap.SeqSetNum(1), flagged, nil).Close(); err != nil {
		t.Fatalf("STORE after EXAMINE->UNSELECT->SELECT = %v, want OK", err)
	}
}

// loudExpungeSession is an imapmemserver session whose Expunge, unlike
// imapmemserver's, writes through the ExpungeWriter it is handed (as a real
// backend does), so a test can see whether the server gives CLOSE a writer that
// reaches the client.
type loudExpungeSession struct{ *imapmemserver.UserSession }

func (s loudExpungeSession) Expunge(w *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if err := w.WriteExpunge(1); err != nil {
		return err
	}
	if err := w.WriteVanished(imap.UIDSetNum(1), false); err != nil {
		return err
	}
	return s.UserSession.Expunge(w, uids)
}

// TestCloseSendsNoExpungeResponses: RFC 3501 §6.4.2 — CLOSE removes the
// \Deleted messages WITHOUT sending untagged EXPUNGE (or VANISHED) responses.
func TestCloseSendsNoExpungeResponses(t *testing.T) {
	var expunges, vanished atomic.Int32
	c, done := newReadOnlyClientServerPairOpts(t, &imapclient.Options{
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Expunge:  func(uint32) { expunges.Add(1) },
			Vanished: func(*imap.VanishedData) { vanished.Add(1) },
		},
	}, func(u *imapmemserver.UserSession) imapserver.Session { return loudExpungeSession{u} })
	defer done()

	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT = %v", err)
	}
	deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}, Silent: true}
	if err := c.Store(imap.SeqSetNum(1), deleted, nil).Close(); err != nil {
		t.Fatalf("STORE = %v", err)
	}
	if err := c.Store(imap.SeqSetNum(2), deleted, nil).Close(); err != nil {
		t.Fatalf("STORE = %v", err)
	}
	if err := c.UnselectAndExpunge().Wait(); err != nil {
		t.Fatalf("CLOSE = %v", err)
	}
	// The mailbox really was expunged.
	data, err := c.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatalf("SELECT after CLOSE = %v", err)
	}
	if data.NumMessages != 0 {
		t.Errorf("NumMessages after CLOSE = %d, want 0", data.NumMessages)
	}
	if n := expunges.Load(); n != 0 {
		t.Errorf("CLOSE sent %d untagged EXPUNGE responses, want 0", n)
	}
	if n := vanished.Load(); n != 0 {
		t.Errorf("CLOSE sent %d VANISHED responses, want 0", n)
	}
}

// TestExpungeMultipleMessages: EXPUNGE of several messages reports each
// message once, and the mailbox ends up empty (imapmemserver queues the
// tracker numbers adjusted for earlier removals).
func TestExpungeMultipleMessages(t *testing.T) {
	c, done := newReadOnlyClientServerPair(t)
	defer done()

	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT = %v", err)
	}
	deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}, Silent: true}
	if err := c.Store(imap.SeqSetNum(1, 2), deleted, nil).Close(); err != nil {
		t.Fatalf("STORE = %v", err)
	}
	seqNums, err := c.Expunge().Collect()
	if err != nil {
		t.Fatalf("EXPUNGE = %v", err)
	}
	if len(seqNums) != 2 {
		t.Errorf("EXPUNGE reported %v, want 2 responses", seqNums)
	}
}

// TestMoveMultipleMessages: a MOVE of several messages empties the source and
// fills the destination (imapmemserver queues adjusted tracker numbers).
func TestMoveMultipleMessages(t *testing.T) {
	c, done := newReadOnlyClientServerPair(t)
	defer done()

	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT = %v", err)
	}
	if _, err := c.Move(imap.SeqSetNum(1, 2), "Archive").Wait(); err != nil {
		t.Fatalf("MOVE = %v", err)
	}
	data, err := c.Select("INBOX", nil).Wait()
	if err != nil || data.NumMessages != 0 {
		t.Fatalf("INBOX after MOVE: %+v, %v; want 0 messages", data, err)
	}
	data, err = c.Select("Archive", nil).Wait()
	if err != nil || data.NumMessages != 2 {
		t.Fatalf("Archive after MOVE: %+v, %v; want 2 messages", data, err)
	}
}
