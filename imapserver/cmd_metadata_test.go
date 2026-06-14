package imapserver_test

import (
	"bufio"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

const (
	metadataTestUsername = "metadata-user"
	metadataTestPassword = "metadata-pass"
)

// metadataSession wraps an imapmemserver UserSession and adds SessionMetadata
// support.  Entries are stored per-mailbox in an in-memory map.
type metadataSession struct {
	*imapmemserver.UserSession
	mu      sync.Mutex
	entries map[string]map[string]*[]byte // mailbox → entry → value
}

func newMetadataSession(u *imapmemserver.User) *metadataSession {
	return &metadataSession{
		UserSession: imapmemserver.NewUserSession(u),
		entries:     make(map[string]map[string]*[]byte),
	}
}

func (s *metadataSession) GetMetadata(mailbox string, entries []string, opts *imapserver.GetMetadataOptions) (*imapserver.GetMetadataData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result := &imapserver.GetMetadataData{
		Mailbox: mailbox,
		Entries: make(map[string]*[]byte),
	}
	mboxEntries := s.entries[mailbox]
	for _, name := range entries {
		var val *[]byte
		if mboxEntries != nil {
			val = mboxEntries[name]
		}
		result.Entries[name] = val
	}
	return result, nil
}

func (s *metadataSession) SetMetadata(mailbox string, entries map[string]*[]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.entries[mailbox] == nil {
		s.entries[mailbox] = make(map[string]*[]byte)
	}
	for name, val := range entries {
		if val == nil {
			delete(s.entries[mailbox], name)
		} else {
			s.entries[mailbox][name] = val
		}
	}
	return nil
}

// newMetadataClientServerPair builds a minimal IMAP server + client pair where
// the session implements SessionMetadata.
func newMetadataClientServerPair(t *testing.T) (*imapclient.Client, func()) {
	t.Helper()

	u := imapmemserver.NewUser(metadataTestUsername, metadataTestPassword)
	u.Create("INBOX", nil)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return newMetadataSession(u), nil, nil
		},
		InsecureAuth: true,
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
		},
	})

	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen() = %v", err)
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() = %v", err)
	}

	c := imapclient.New(conn, nil)
	if err := c.Login(metadataTestUsername, metadataTestPassword).Wait(); err != nil {
		t.Fatalf("Login() = %v", err)
	}

	return c, func() {
		c.Close()
		srv.Close()
	}
}

// TestMetadata_Capability checks that METADATA and METADATA-SERVER appear in
// CAPABILITY when the session implements SessionMetadata.
func TestMetadata_Capability(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	caps := c.Caps()
	if !caps.Has(imap.CapMetadata) {
		t.Error("CAPABILITY: missing METADATA")
	}
	if !caps.Has(imap.CapMetadataServer) {
		t.Error("CAPABILITY: missing METADATA-SERVER")
	}
}

// TestMetadata_SetGet checks that SETMETADATA stores a value and GETMETADATA
// retrieves it.
func TestMetadata_SetGet(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	val := []byte("hello world")
	entries := map[string]*[]byte{
		"/private/comment": &val,
	}
	if err := c.SetMetadata("INBOX", entries).Wait(); err != nil {
		t.Fatalf("SetMetadata() = %v", err)
	}

	data, err := c.GetMetadata("INBOX", []string{"/private/comment"}, nil).Wait()
	if err != nil {
		t.Fatalf("GetMetadata() = %v", err)
	}
	if data == nil {
		t.Fatal("GetMetadata() returned nil data")
	}
	got, ok := data.Entries["/private/comment"]
	if !ok {
		t.Fatalf("GetMetadata() result missing /private/comment; entries = %v", data.Entries)
	}
	if got == nil {
		t.Fatal("GetMetadata() /private/comment = nil, want value")
	}
	if string(*got) != "hello world" {
		t.Errorf("GetMetadata() /private/comment = %q, want %q", string(*got), "hello world")
	}
}

// TestMetadata_SetNilRemoves checks that setting an entry to nil (NIL on the
// wire) removes it.
func TestMetadata_SetNilRemoves(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	// Seed a value
	val := []byte("seed")
	if err := c.SetMetadata("INBOX", map[string]*[]byte{"/private/comment": &val}).Wait(); err != nil {
		t.Fatalf("SetMetadata (seed) = %v", err)
	}

	// Remove it via NIL
	if err := c.SetMetadata("INBOX", map[string]*[]byte{"/private/comment": nil}).Wait(); err != nil {
		t.Fatalf("SetMetadata (remove) = %v", err)
	}

	// Should now report absent (nil value)
	data, err := c.GetMetadata("INBOX", []string{"/private/comment"}, nil).Wait()
	if err != nil {
		t.Fatalf("GetMetadata after remove = %v", err)
	}
	got, ok := data.Entries["/private/comment"]
	if !ok {
		// session returns absent as nil; both nil-value and missing key are acceptable
		return
	}
	if got != nil {
		t.Errorf("after NIL removal, /private/comment = %q, want absent", string(*got))
	}
}

// TestMetadata_ServerLevel checks GETMETADATA/SETMETADATA with mailbox = ""
// (server-level metadata).
func TestMetadata_ServerLevel(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	val := []byte("server-annotation")
	if err := c.SetMetadata("", map[string]*[]byte{"/shared/admin": &val}).Wait(); err != nil {
		t.Fatalf("SetMetadata (server-level) = %v", err)
	}

	data, err := c.GetMetadata("", []string{"/shared/admin"}, nil).Wait()
	if err != nil {
		t.Fatalf("GetMetadata (server-level) = %v", err)
	}
	got, ok := data.Entries["/shared/admin"]
	if !ok || got == nil {
		t.Fatalf("GetMetadata server-level /shared/admin missing or nil; entries = %v", data.Entries)
	}
	if string(*got) != "server-annotation" {
		t.Errorf("GetMetadata server-level /shared/admin = %q, want %q", string(*got), "server-annotation")
	}
}

// TestMetadata_MultipleEntries checks that multiple entries can be set and
// retrieved in a single command pair.
func TestMetadata_MultipleEntries(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	val1 := []byte("note one")
	val2 := []byte("note two")
	entries := map[string]*[]byte{
		"/private/comment":   &val1,
		"/private/something": &val2,
	}
	if err := c.SetMetadata("INBOX", entries).Wait(); err != nil {
		t.Fatalf("SetMetadata multi = %v", err)
	}

	data, err := c.GetMetadata("INBOX", []string{"/private/comment", "/private/something"}, nil).Wait()
	if err != nil {
		t.Fatalf("GetMetadata multi = %v", err)
	}

	for key, wantBytes := range entries {
		got, ok := data.Entries[key]
		if !ok || got == nil {
			t.Errorf("GetMetadata multi: %q missing or nil", key)
			continue
		}
		if string(*got) != string(*wantBytes) {
			t.Errorf("GetMetadata multi: %q = %q, want %q", key, string(*got), string(*wantBytes))
		}
	}
}

// TestMetadata_MaxSizeOption checks that the MAXSIZE option is accepted without
// error (parse-and-ignore: the stub does not enforce the size limit).
func TestMetadata_MaxSizeOption(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	val := []byte("shortval")
	if err := c.SetMetadata("INBOX", map[string]*[]byte{"/private/x": &val}).Wait(); err != nil {
		t.Fatalf("SetMetadata = %v", err)
	}

	maxSize := uint32(1024)
	opts := &imapclient.GetMetadataOptions{MaxSize: &maxSize}
	_, err := c.GetMetadata("INBOX", []string{"/private/x"}, opts).Wait()
	if err != nil {
		t.Fatalf("GetMetadata with MAXSIZE = %v", err)
	}
}

// TestMetadata_DepthOption checks that the DEPTH option is accepted without error.
func TestMetadata_DepthOption(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	val := []byte("depthval")
	if err := c.SetMetadata("INBOX", map[string]*[]byte{"/private/y": &val}).Wait(); err != nil {
		t.Fatalf("SetMetadata = %v", err)
	}

	opts := &imapclient.GetMetadataOptions{Depth: imapclient.GetMetadataDepthInfinity}
	_, err := c.GetMetadata("INBOX", []string{"/private/y"}, opts).Wait()
	if err != nil {
		t.Fatalf("GetMetadata with DEPTH infinity = %v", err)
	}
}

// TestMetadata_BinaryValueRoundTrip checks that a value containing NUL and other
// non-printable bytes (which forces literal encoding on the wire) round-trips
// byte-for-byte through SETMETADATA/GETMETADATA.
func TestMetadata_BinaryValueRoundTrip(t *testing.T) {
	c, cleanup := newMetadataClientServerPair(t)
	defer cleanup()

	binary := []byte{0x00, 0x01, 0x02, 'a', 0x00, 0xff, '\r', '\n', 0x7f, 'z'}
	if err := c.SetMetadata("INBOX", map[string]*[]byte{"/private/blob": &binary}).Wait(); err != nil {
		t.Fatalf("SetMetadata (binary) = %v", err)
	}

	data, err := c.GetMetadata("INBOX", []string{"/private/blob"}, nil).Wait()
	if err != nil {
		t.Fatalf("GetMetadata (binary) = %v", err)
	}
	got, ok := data.Entries["/private/blob"]
	if !ok || got == nil {
		t.Fatalf("GetMetadata (binary): /private/blob missing or nil; entries = %v", data.Entries)
	}
	if string(*got) != string(binary) {
		t.Errorf("binary value round-trip mismatch:\n got %v\nwant %v", *got, binary)
	}
}

// newRawMetadataServer starts a METADATA-capable server and returns a raw TCP
// connection to it (NOT wrapped by the go-imap client), reading past the
// untagged greeting, so the caller can drive the protocol byte-for-byte.
func newRawMetadataServer(t *testing.T) (net.Conn, *bufio.Reader, func()) {
	t.Helper()

	u := imapmemserver.NewUser(metadataTestUsername, metadataTestPassword)
	u.Create("INBOX", nil)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return newMetadataSession(u), nil, nil
		},
		InsecureAuth: true,
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
		},
	})

	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen() = %v", err)
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() = %v", err)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	br := bufio.NewReader(conn)
	// Read the untagged "* OK ..." greeting.
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("reading greeting: %v", err)
	}

	cleanup := func() {
		conn.Close()
		srv.Close()
	}
	return conn, br, cleanup
}

// rawSendCommand writes a raw command line and reads response lines until the
// tagged response for tag is seen, returning all collected lines joined by "\n".
func rawSendCommand(t *testing.T, conn net.Conn, br *bufio.Reader, tag, line string) string {
	t.Helper()
	if _, err := conn.Write([]byte(line)); err != nil {
		t.Fatalf("writing %q: %v", line, err)
	}
	var sb strings.Builder
	for {
		resp, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading response after %q: %v (got so far: %q)", line, err, sb.String())
		}
		sb.WriteString(resp)
		if strings.HasPrefix(resp, tag+" ") {
			break
		}
	}
	return sb.String()
}

// TestMetadata_RawWireRFCOrder is a raw-wire regression test (bypassing the
// go-imap client) that verifies the server accepts the RFC 5464 §5
// options-FIRST order that real clients (Thunderbird/Dovecot/mutt) send.
func TestMetadata_RawWireRFCOrder(t *testing.T) {
	conn, br, cleanup := newRawMetadataServer(t)
	defer cleanup()

	// Authenticate.
	if resp := rawSendCommand(t, conn, br, "a1",
		"a1 LOGIN "+metadataTestUsername+" "+metadataTestPassword+"\r\n"); !strings.Contains(resp, "a1 OK") {
		t.Fatalf("LOGIN failed: %q", resp)
	}

	// Seed a value.
	if resp := rawSendCommand(t, conn, br, "a2",
		"a2 SETMETADATA INBOX (/private/comment \"hello\")\r\n"); !strings.Contains(resp, "a2 OK") {
		t.Fatalf("SETMETADATA failed: %q", resp)
	}

	// RFC options-first order: GETMETADATA (DEPTH 1) INBOX (/private/comment)
	resp := rawSendCommand(t, conn, br, "a3",
		"a3 GETMETADATA (DEPTH 1) INBOX (/private/comment)\r\n")
	if !strings.Contains(resp, "* METADATA INBOX (\"/private/comment\" \"hello\")") {
		t.Errorf("GETMETADATA (DEPTH 1) response missing expected METADATA line:\n%s", resp)
	}
	if !strings.Contains(resp, "a3 OK") {
		t.Errorf("GETMETADATA (DEPTH 1) not tagged OK:\n%s", resp)
	}

	// RFC options-first order with MAXSIZE: GETMETADATA (MAXSIZE 1024) INBOX (/private/comment)
	resp = rawSendCommand(t, conn, br, "a4",
		"a4 GETMETADATA (MAXSIZE 1024) INBOX (/private/comment)\r\n")
	if !strings.Contains(resp, "* METADATA INBOX (\"/private/comment\" \"hello\")") {
		t.Errorf("GETMETADATA (MAXSIZE 1024) response missing expected METADATA line:\n%s", resp)
	}
	if !strings.Contains(resp, "a4 OK") {
		t.Errorf("GETMETADATA (MAXSIZE 1024) not tagged OK:\n%s", resp)
	}

	// RFC options-first with a single bare (non-parenthesized) entry.
	resp = rawSendCommand(t, conn, br, "a5",
		"a5 GETMETADATA (DEPTH infinity) INBOX /private/comment\r\n")
	if !strings.Contains(resp, "* METADATA INBOX (\"/private/comment\" \"hello\")") {
		t.Errorf("GETMETADATA bare-entry response missing expected METADATA line:\n%s", resp)
	}
	if !strings.Contains(resp, "a5 OK") {
		t.Errorf("GETMETADATA bare-entry not tagged OK:\n%s", resp)
	}
}

// TestMetadata_RawWireLegacyOrder verifies the server still accepts the legacy
// mailbox-FIRST order (the order older go-imap clients emitted), so we remain
// backwards-compatible while also supporting the RFC order.
func TestMetadata_RawWireLegacyOrder(t *testing.T) {
	conn, br, cleanup := newRawMetadataServer(t)
	defer cleanup()

	if resp := rawSendCommand(t, conn, br, "b1",
		"b1 LOGIN "+metadataTestUsername+" "+metadataTestPassword+"\r\n"); !strings.Contains(resp, "b1 OK") {
		t.Fatalf("LOGIN failed: %q", resp)
	}
	if resp := rawSendCommand(t, conn, br, "b2",
		"b2 SETMETADATA INBOX (/private/comment \"hi\")\r\n"); !strings.Contains(resp, "b2 OK") {
		t.Fatalf("SETMETADATA failed: %q", resp)
	}

	// Legacy mailbox-first with options after the mailbox.
	resp := rawSendCommand(t, conn, br, "b3",
		"b3 GETMETADATA INBOX (DEPTH 1) (/private/comment)\r\n")
	if !strings.Contains(resp, "* METADATA INBOX (\"/private/comment\" \"hi\")") {
		t.Errorf("legacy-order response missing expected METADATA line:\n%s", resp)
	}
	if !strings.Contains(resp, "b3 OK") {
		t.Errorf("legacy-order not tagged OK:\n%s", resp)
	}

	// Legacy mailbox-first without options (plain entries list).
	resp = rawSendCommand(t, conn, br, "b4",
		"b4 GETMETADATA INBOX (/private/comment)\r\n")
	if !strings.Contains(resp, "* METADATA INBOX (\"/private/comment\" \"hi\")") {
		t.Errorf("legacy no-options response missing expected METADATA line:\n%s", resp)
	}
	if !strings.Contains(resp, "b4 OK") {
		t.Errorf("legacy no-options not tagged OK:\n%s", resp)
	}
}

// TestMetadata_RawWireNilRemoves verifies via raw wire that SETMETADATA with a
// NIL value removes the entry (subsequent GETMETADATA returns NIL).
func TestMetadata_RawWireNilRemoves(t *testing.T) {
	conn, br, cleanup := newRawMetadataServer(t)
	defer cleanup()

	if resp := rawSendCommand(t, conn, br, "c1",
		"c1 LOGIN "+metadataTestUsername+" "+metadataTestPassword+"\r\n"); !strings.Contains(resp, "c1 OK") {
		t.Fatalf("LOGIN failed: %q", resp)
	}
	if resp := rawSendCommand(t, conn, br, "c2",
		"c2 SETMETADATA INBOX (/private/comment \"seed\")\r\n"); !strings.Contains(resp, "c2 OK") {
		t.Fatalf("SETMETADATA seed failed: %q", resp)
	}
	// Remove via NIL.
	if resp := rawSendCommand(t, conn, br, "c3",
		"c3 SETMETADATA INBOX (/private/comment NIL)\r\n"); !strings.Contains(resp, "c3 OK") {
		t.Fatalf("SETMETADATA NIL failed: %q", resp)
	}
	// GETMETADATA should now report the entry as NIL (absent).
	resp := rawSendCommand(t, conn, br, "c4",
		"c4 GETMETADATA INBOX (/private/comment)\r\n")
	if !strings.Contains(resp, "* METADATA INBOX (\"/private/comment\" NIL)") {
		t.Errorf("after NIL removal, expected NIL value in response:\n%s", resp)
	}
	if !strings.Contains(resp, "c4 OK") {
		t.Errorf("GETMETADATA after removal not tagged OK:\n%s", resp)
	}
}
