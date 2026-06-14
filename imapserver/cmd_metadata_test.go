package imapserver_test

import (
	"net"
	"sync"
	"testing"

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
