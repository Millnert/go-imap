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

// quotaSetSession additionally implements SessionSetQuota.
type quotaSetSession struct {
	quotaSession
	limits map[imap.QuotaResourceType]int64 // tracks last SetQuota call
}

func (s *quotaSetSession) SetQuota(root string, limits map[imap.QuotaResourceType]int64) error {
	s.limits = limits
	return nil
}

func (s *quotaSetSession) GetQuota(root string) (*imapserver.QuotaData, error) {
	resources := map[imap.QuotaResourceType]imapserver.QuotaResource{
		imap.QuotaResourceStorage: {Usage: 512, Limit: 4096},
		imap.QuotaResourceMessage: {Usage: 10, Limit: 500},
	}
	// Overlay any limits set via SetQuota
	for k, v := range s.limits {
		r := resources[k]
		r.Limit = v
		resources[k] = r
	}
	return &imapserver.QuotaData{Root: root, Resources: resources}, nil
}

// newQuotaClientServerPair builds a minimal IMAP server + client pair where
// the session implements SessionQuota (and optionally SessionSetQuota).
//
// The session is pre-built from a known User so there is no need to implement
// Login from scratch — we reuse imapmemserver.NewUserSession which handles all
// the standard IMAP session logic; the quota methods are added on top.
func newQuotaClientServerPair(t *testing.T, setQuota bool) (*imapclient.Client, func()) {
	t.Helper()

	u := imapmemserver.NewUser(quotaTestUsername, quotaTestPassword)
	u.Create("INBOX", nil)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			// Produce a fresh UserSession per connection (Login validates credentials
			// via the embedded imapmemserver.UserSession.Login method).
			userSess := imapmemserver.NewUserSession(u)
			if setQuota {
				return &quotaSetSession{
					quotaSession: quotaSession{UserSession: userSess},
				}, nil, nil
			}
			return &quotaSession{UserSession: userSess}, nil, nil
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
	c, cleanup := newQuotaClientServerPair(t, false)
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
	if !hasMessage {
		t.Error("CAPABILITY: missing QUOTA=RES-MESSAGE")
	}
}

// TestQuota_GetQuota checks that GETQUOTA round-trips usage and limit values.
func TestQuota_GetQuota(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, false)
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
	c, cleanup := newQuotaClientServerPair(t, false)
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

// TestQuota_SetQuota checks that SETQUOTA is dispatched correctly and triggers a
// * QUOTA response that the client receives.
func TestQuota_SetQuota(t *testing.T) {
	c, cleanup := newQuotaClientServerPair(t, true)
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
