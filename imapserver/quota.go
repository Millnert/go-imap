package imapserver

import "github.com/emersion/go-imap/v2"

// QuotaResource is a single resource's usage and limit (RFC 9208).
type QuotaResource struct {
	Usage int64
	Limit int64
}

// QuotaData is a QUOTA response payload (RFC 9208 section 3.1).
type QuotaData struct {
	Root      string
	Resources map[imap.QuotaResourceType]QuotaResource
}

// SessionQuota is an IMAP session that supports the QUOTA extension (RFC 9208).
//
// When a session implements this interface, the server will advertise the QUOTA
// capability and handle GETQUOTA and GETQUOTAROOT commands.
type SessionQuota interface {
	Session

	// GetQuota returns the quota for the given quota root.
	GetQuota(root string) (*QuotaData, error)

	// GetQuotaRoot returns the quota roots and their quotas for the given mailbox.
	// roots is the list of quota root names; quotas contains the QuotaData for each root.
	GetQuotaRoot(mailbox string) (roots []string, quotas []*QuotaData, err error)
}

// SessionSetQuota is an IMAP session that supports the SETQUOTA command (RFC 9208).
//
// This is typically an admin-only operation. Sessions that implement this
// interface will also advertise QUOTASET in addition to QUOTA.
type SessionSetQuota interface {
	SessionQuota

	// SetQuota sets the resource limits for the given quota root.
	// An empty limits map removes all resource limits.
	SetQuota(root string, limits map[imap.QuotaResourceType]int64) error
}
