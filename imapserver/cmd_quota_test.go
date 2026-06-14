package imapserver_test

import (
	"net"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

const (
	quotaTestUsername = "quota-user"
	quotaTestPassword = "quota-pass"
)

// quotaSession wraps a memserver UserSession and adds SessionQuota support.
type quotaSession struct {
	*imapmemserver.UserSession
}

// GetQuota returns fixed quota data for testing.
func (s *quotaSession) GetQuota(root string) (*imapserver.QuotaData, error) {
	return &imapserver.QuotaData{
		Root: root,
		Resources: map[imap.QuotaResourceType]imapserver.QuotaResource{
			imap.QuotaResourceStorage: {Usage: 512, Limit: 4096},
			imap.QuotaResourceMessage: {Usage: 10, Limit: 500},
		},
	}, nil
}

// GetQuotaRoot returns fixed quota root data for the INBOX.
func (s *quotaSession) GetQuotaRoot(mailbox string) ([]string, []*imapserver.QuotaData, error) {
	roots := []string{"user/" + quotaTestUsername}
	quotas := []*imapserver.QuotaData{
		{
			Root: "user/" + quotaTestUsername,
			Resources: map[imap.QuotaResourceType]imapserver.QuotaResource{
				imap.QuotaResourceStorage: {Usage: 512, Limit: 4096},
				imap.QuotaResourceMessage: {Usage: 10, Limit: 500},
			},
		},
	}
	return roots, quotas, nil
}

// noRootQuotaSession implements SessionQuota but reports that the mailbox has
// no quota root: GETQUOTAROOT returns an empty roots list and no QuotaData.
type noRootQuotaSession struct {
	*imapmemserver.UserSession
}

func (s *noRootQuotaSession) GetQuota(root string) (*imapserver.QuotaData, error) {
	return &imapserver.QuotaData{Root: root}, nil
}

func (s *noRootQuotaSession) GetQuotaRoot(mailbox string) ([]string, []*imapserver.QuotaData, error) {
	return nil, nil, nil
}

// quotaSetSession additionally implements SessionSetQuota.
//
// limits holds the full set of resource limits for the (single) root. SetQuota
// replaces it wholesale so the empty-list removal path produces an empty map,
// and GetQuota reflects exactly the limits currently set.
type quotaSetSession struct {
	quotaSession
	limits map[imap.QuotaResourceType]int64 // current limits (replaced by SetQuota)
}

func (s *quotaSetSession) SetQuota(root string, limits map[imap.QuotaResourceType]int64) error {
	s.limits = limits
	return nil
}

func (s *quotaSetSession) GetQuota(root string) (*imapserver.QuotaData, error) {
	resources := make(map[imap.QuotaResourceType]imapserver.QuotaResource)
	for k, v := range s.limits {
		resources[k] = imapserver.QuotaResource{Usage: 0, Limit: v}
	}
	return &imapserver.QuotaData{Root: root, Resources: resources}, nil
}

// quotaSessionKind selects which SessionQuota implementation the test server uses.
type quotaSessionKind int

const (
	quotaKindBasic  quotaSessionKind = iota // quotaSession (read-only)
	quotaKindSet                            // quotaSetSession (SessionSetQuota)
	quotaKindNoRoot                         // noRootQuotaSession (mailbox has no root)
)

// newQuotaClientServerPair builds a minimal IMAP server + client pair where
// the session implements SessionQuota (and optionally SessionSetQuota).
//
// The session is pre-built from a known User so there is no need to implement
// Login from scratch — we reuse imapmemserver.NewUserSession which handles all
// the standard IMAP session logic; the quota methods are added on top.
func newQuotaClientServerPair(t *testing.T, kind quotaSessionKind) (*imapclient.Client, func()) {
	t.Helper()

	u := imapmemserver.NewUser(quotaTestUsername, quotaTestPassword)
	u.Create("INBOX", nil)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			// Produce a fresh UserSession per connection (Login validates credentials
			// via the embedded imapmemserver.UserSession.Login method).
			userSess := imapmemserver.NewUserSession(u)
			switch kind {
			case quotaKindSet:
				return &quotaSetSession{
					quotaSession: quotaSession{UserSession: userSess},
				}, nil, nil
			case quotaKindNoRoot:
				return &noRootQuotaSession{UserSession: userSess}, nil, nil
			default:
				return &quotaSession{UserSession: userSess}, nil, nil
			}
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
	if err := c.Login(quotaTestUsername, quotaTestPassword).Wait(); err != nil {
		t.Fatalf("Login() = %v", err)
	}

	return c, func() {
		c.Close()
		srv.Close()
	}
}

// TestQuota_Capability checks that QUOTA (and QUOTA=RES-*) appear in CAPABILITY
// when the session implements SessionQuota.
func TestQuota_Capability(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindBasic)
	defer cleanup()

	caps := c.Caps()
	if !caps.Has(imap.CapQuota) {
		t.Error("CAPABILITY: missing QUOTA")
	}
	resTypes := caps.QuotaResourceTypes()
	hasStorage, hasMessage := false, false
	for _, rt := range resTypes {
		switch rt {
		case imap.QuotaResourceStorage:
			hasStorage = true
		case imap.QuotaResourceMessage:
			hasMessage = true
		}
	}
	if !hasStorage {
		t.Error("CAPABILITY: missing QUOTA=RES-STORAGE")
	}
	// The server advertises only the resource types it actually reports. STORAGE
	// is reported; MESSAGE is NOT, so QUOTA=RES-MESSAGE must NOT be advertised.
	if hasMessage {
		t.Error("CAPABILITY: unexpected QUOTA=RES-MESSAGE (server reports only STORAGE)")
	}
}

// TestQuota_GetQuota checks that GETQUOTA round-trips usage and limit values.
func TestQuota_GetQuota(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindBasic)
	defer cleanup()

	data, err := c.GetQuota("testroot").Wait()
	if err != nil {
		t.Fatalf("GetQuota().Wait() = %v", err)
	}
	if data == nil {
		t.Fatal("GetQuota() returned nil data")
	}
	if data.Root != "testroot" {
		t.Errorf("QuotaData.Root = %q, want %q", data.Root, "testroot")
	}

	storage, ok := data.Resources[imap.QuotaResourceStorage]
	if !ok {
		t.Fatal("QuotaData.Resources missing STORAGE")
	}
	if storage.Usage != 512 {
		t.Errorf("STORAGE.Usage = %d, want 512", storage.Usage)
	}
	if storage.Limit != 4096 {
		t.Errorf("STORAGE.Limit = %d, want 4096", storage.Limit)
	}

	message, ok := data.Resources[imap.QuotaResourceMessage]
	if !ok {
		t.Fatal("QuotaData.Resources missing MESSAGE")
	}
	if message.Usage != 10 {
		t.Errorf("MESSAGE.Usage = %d, want 10", message.Usage)
	}
	if message.Limit != 500 {
		t.Errorf("MESSAGE.Limit = %d, want 500", message.Limit)
	}
}

// TestQuota_GetQuotaRoot checks that GETQUOTAROOT returns the expected roots and quotas.
func TestQuota_GetQuotaRoot(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindBasic)
	defer cleanup()

	quotas, err := c.GetQuotaRoot("INBOX").Wait()
	if err != nil {
		t.Fatalf("GetQuotaRoot().Wait() = %v", err)
	}
	if len(quotas) != 1 {
		t.Fatalf("GetQuotaRoot() returned %d quota(s), want 1", len(quotas))
	}

	q := quotas[0]
	expectedRoot := "user/" + quotaTestUsername
	if q.Root != expectedRoot {
		t.Errorf("QuotaData.Root = %q, want %q", q.Root, expectedRoot)
	}
	if q.Resources[imap.QuotaResourceStorage].Limit != 4096 {
		t.Errorf("STORAGE.Limit = %d, want 4096", q.Resources[imap.QuotaResourceStorage].Limit)
	}
}

// TestQuota_GetQuotaRootNoRoot checks that GETQUOTAROOT on a mailbox with no
// quota root emits "* QUOTAROOT <mailbox>" with zero roots and no "* QUOTA"
// line, and the client parses it without error (empty quotas slice).
func TestQuota_GetQuotaRootNoRoot(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindNoRoot)
	defer cleanup()

	quotas, err := c.GetQuotaRoot("INBOX").Wait()
	if err != nil {
		t.Fatalf("GetQuotaRoot().Wait() = %v", err)
	}
	if len(quotas) != 0 {
		t.Errorf("GetQuotaRoot() returned %d quota(s), want 0", len(quotas))
	}
}

// TestQuota_SetQuota checks that SETQUOTA is dispatched correctly and triggers a
// * QUOTA response that the client receives.
func TestQuota_SetQuota(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindSet)
	defer cleanup()

	// Verify QUOTASET is advertised when session implements SessionSetQuota.
	if !c.Caps().Has(imap.CapQuotaSet) {
		t.Error("CAPABILITY: missing QUOTASET")
	}

	limits := map[imap.QuotaResourceType]int64{
		imap.QuotaResourceStorage: 8192,
	}
	if err := c.SetQuota("testroot", limits).Wait(); err != nil {
		t.Fatalf("SetQuota().Wait() = %v", err)
	}

	// Verify the new limit is reflected via GETQUOTA.
	data, err := c.GetQuota("testroot").Wait()
	if err != nil {
		t.Fatalf("GetQuota().Wait() after SetQuota = %v", err)
	}
	if data.Resources[imap.QuotaResourceStorage].Limit != 8192 {
		t.Errorf("STORAGE.Limit after SetQuota = %d, want 8192",
			data.Resources[imap.QuotaResourceStorage].Limit)
	}
}

// TestQuota_SetQuotaMultiResource checks that a SETQUOTA carrying multiple
// resources is parsed and applied (both limits land in the limits map).
func TestQuota_SetQuotaMultiResource(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindSet)
	defer cleanup()

	limits := map[imap.QuotaResourceType]int64{
		imap.QuotaResourceStorage: 8192,
		imap.QuotaResourceMessage: 1000,
	}
	if err := c.SetQuota("testroot", limits).Wait(); err != nil {
		t.Fatalf("SetQuota().Wait() = %v", err)
	}

	data, err := c.GetQuota("testroot").Wait()
	if err != nil {
		t.Fatalf("GetQuota().Wait() after SetQuota = %v", err)
	}
	if got := data.Resources[imap.QuotaResourceStorage].Limit; got != 8192 {
		t.Errorf("STORAGE.Limit = %d, want 8192", got)
	}
	if got := data.Resources[imap.QuotaResourceMessage].Limit; got != 1000 {
		t.Errorf("MESSAGE.Limit = %d, want 1000", got)
	}
}

// TestQuota_SetQuotaRemoveAll checks the empty-list "()" removal path: SETQUOTA
// with no resources clears all limits, and the subsequent GETQUOTA reports an
// empty resource set.
func TestQuota_SetQuotaRemoveAll(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindSet)
	defer cleanup()

	// First set a limit so there is something to remove.
	if err := c.SetQuota("testroot", map[imap.QuotaResourceType]int64{
		imap.QuotaResourceStorage: 8192,
	}).Wait(); err != nil {
		t.Fatalf("SetQuota().Wait() (seed) = %v", err)
	}

	// Now send SETQUOTA testroot () to clear all limits.
	if err := c.SetQuota("testroot", nil).Wait(); err != nil {
		t.Fatalf("SetQuota(nil).Wait() = %v", err)
	}

	data, err := c.GetQuota("testroot").Wait()
	if err != nil {
		t.Fatalf("GetQuota().Wait() after removal = %v", err)
	}
	if len(data.Resources) != 0 {
		t.Errorf("Resources after removal = %v, want empty", data.Resources)
	}
}

// TestQuota_CaseInsensitiveResource checks that a lowercase resource name in
// SETQUOTA is normalized to its canonical upper-case form (RFC 9208 §7).
func TestQuota_CaseInsensitiveResource(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, quotaKindSet)
	defer cleanup()

	// The imapclient SetQuota encodes the key verbatim, so passing a lowercase
	// QuotaResourceType sends a lowercase resource atom on the wire; the server
	// must normalize it to STORAGE.
	limits := map[imap.QuotaResourceType]int64{
		imap.QuotaResourceType("storage"): 8192,
	}
	if err := c.SetQuota("testroot", limits).Wait(); err != nil {
		t.Fatalf("SetQuota().Wait() = %v", err)
	}

	data, err := c.GetQuota("testroot").Wait()
	if err != nil {
		t.Fatalf("GetQuota().Wait() = %v", err)
	}
	if got := data.Resources[imap.QuotaResourceStorage].Limit; got != 8192 {
		t.Errorf("STORAGE.Limit after lowercase set = %d, want 8192 (case-insensitive normalization failed)", got)
	}
}
