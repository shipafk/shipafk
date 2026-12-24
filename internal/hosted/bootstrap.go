package hosted

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
)

const (
	bootstrapPath = "/v1/bootstrap"
	linkTTL       = time.Hour        // the owner pairing link the control plane shows
	callWindow    = 2 * time.Minute  // every try starts within this time
	tryTimeout    = 10 * time.Second // five tries and their waits stay inside callWindow
	maxAnswer     = 4096             // bytes of an answer read before the connection is reused
)

// retryWaits are the pauses between the five tries.
var retryWaits = [...]time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}

// The meta keys of the first contact. Each holds only the SHA-256 of a bootstrap token.
const (
	metaTokenHash   = "bootstrap_token_hash"   // the last token used successfully
	metaResetHash   = "bootstrap_reset_hash"   // the last token the owner's devices were revoked for
	metaUnclearHash = "bootstrap_unclear_hash" // a token sent without getting a clear answer
)

// Fixed messages: they never quote the token, the pairing link or an answer.
var (
	errAddress  = errors.New("hosted: the control plane address is not an https origin")
	errRefused  = errors.New("hosted: the control plane refused the first contact")
	errNoAnswer = errors.New("hosted: the control plane did not accept the first contact in time")
)

// Revoker revokes a device on behalf of a member; *member.Service is one.
type Revoker interface {
	Revoke(ctx context.Context, deviceID, by string) error
}

// BootstrapConfig configures the first contact. Link builds the PROTOCOL 2.5 pairing
// string of a pairing token. A nil Logger discards; a nil Transport is the default one.
type BootstrapConfig struct {
	DB        *sql.DB
	Server    *identity.Server
	Invites   *invite.Service
	Devices   Revoker
	Link      func(token string) (string, error)
	Clock     clock.Clock
	Logger    *slog.Logger
	Transport http.RoundTripper
}

// Call is a prepared first contact, with its pairing link made.
type Call struct {
	cfg      BootstrapConfig
	log      *slog.Logger
	client   *http.Client
	origin   string
	hash     string // of the token
	inviteID string
	body     []byte // holds the token and the pairing secret: never log it
}

type bootstrapPairing struct {
	URI       string `json:"uri"`
	ExpiresAt int64  `json:"expires_at"`
}

type bootstrapBody struct {
	Token         string           `json:"token"`
	ServerID      string           `json:"server_id"`
	ServerSignKey []byte           `json:"server_sign_key"`
	NoiseKey      []byte           `json:"server_noise_key"`
	Pairing       bootstrapPairing `json:"pairing"`
}

// Prepare does everything of the first contact that must happen before a device can
// connect. It returns a nil Call when this token was already used. A token other than the
// last one used successfully is a pairing reset: every device of the owner is revoked,
// once per token; on a new workspace there is none. Then it makes the pairing link.
func Prepare(ctx context.Context, cfg BootstrapConfig, cred *Credentials) (*Call, error) {
	origin, err := httpsOrigin(cred.controlURL)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(cred.token))
	c := &Call{cfg: cfg, log: cfg.Logger, origin: origin, hash: hex.EncodeToString(sum[:])}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}

	used, err := c.meta(ctx, metaTokenHash)
	if err != nil || used == c.hash {
		return nil, err
	}
	var owner string
	err = cfg.DB.QueryRowContext(ctx, `SELECT id FROM members WHERE role = 'owner' AND removed_at IS NULL`).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("hosted: find the owner: %w", err)
	}
	reset, err := c.meta(ctx, metaResetHash)
	if err != nil {
		return nil, err
	}
	// Once per token: a device paired with this token's link survives the next start.
	if reset != c.hash {
		if owner != "" {
			if err := c.revokeOwner(ctx, owner); err != nil {
				return nil, err
			}
		}
		if err := c.setMeta(ctx, c.cfg.DB, metaResetHash, c.hash); err != nil {
			return nil, err
		}
	}

	req := invite.Request{Kind: invite.KindOwner, TTL: linkTTL}
	if owner != "" {
		req.Kind, req.MemberID = invite.KindDevice, owner
	}
	created, err := cfg.Invites.Create(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("hosted: create the pairing invite: %w", err)
	}
	c.inviteID = created.ID
	uri, err := cfg.Link(created.Token)
	if err == nil {
		c.body, err = json.Marshal(bootstrapBody{
			Token: cred.token, ServerID: cfg.Server.ID(),
			ServerSignKey: cfg.Server.SignPublic(), NoiseKey: cfg.Server.NoisePublic(),
			Pairing: bootstrapPairing{URI: uri, ExpiresAt: created.ExpiresAt.UnixMilli()},
		})
	}
	if err != nil {
		c.dropInvite(ctx)
		return nil, fmt.Errorf("hosted: build the pairing link: %w", err)
	}

	rt := cfg.Transport
	if rt == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		rt = t
	}
	// A redirect could send the token elsewhere, so none is followed.
	c.client = &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return c, nil
}

// httpsOrigin accepts only https://host[:port], with an optional final slash.
func httpsOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errAddress
	}
	return "https://" + u.Host, nil
}

// revokeOwner revokes every active device of the owner. It also deletes the unused invites
// for a device of the owner and all that the owner made: one made on a lost device could
// otherwise let someone in after the reset. Invites of other members stay.
func (c *Call) revokeOwner(ctx context.Context, owner string) error {
	rows, err := c.cfg.DB.QueryContext(ctx, `SELECT id FROM devices WHERE member_id = ? AND revoked_at IS NULL`, owner)
	if err != nil {
		return fmt.Errorf("hosted: list the owner's devices: %w", err)
	}
	defer rows.Close()
	var devices []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("hosted: list the owner's devices: %w", err)
		}
		devices = append(devices, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("hosted: list the owner's devices: %w", err)
	}
	invites, err := c.cfg.Invites.List(ctx)
	if err != nil {
		return fmt.Errorf("hosted: list the invites: %w", err)
	}
	for _, in := range invites {
		ownDevice := in.Kind == invite.KindDevice && in.MemberID == owner
		if !in.UsedAt.IsZero() || !ownDevice && in.CreatedBy != owner {
			continue
		}
		if err := c.cfg.Invites.Revoke(ctx, in.ID); err != nil && !errors.Is(err, invite.ErrNotFound) {
			return fmt.Errorf("hosted: delete an invite of the owner: %w", err)
		}
	}
	for _, id := range devices {
		if err := c.cfg.Devices.Revoke(ctx, id, owner); err != nil {
			return fmt.Errorf("hosted: revoke a device of the owner: %w", err)
		}
	}
	return nil
}

// Send posts the first contact: at most five tries within two minutes, until one is
// accepted or ctx ends. The token works once, so a 403 that follows a try without a clear
// answer (a network error or 5xx), in this run or an earlier one, is success.
func (c *Call) Send(ctx context.Context) error {
	defer c.client.CloseIdleConnections()
	earlier, err := c.meta(ctx, metaUnclearHash)
	if err != nil {
		return err
	}
	clk := c.cfg.Clock
	deadline := clk.Now().Add(callWindow)
	unclear := false // a try of this run, which carried this link, got no clear answer
	for try := 0; ; try++ {
		status, err := c.post(ctx)
		switch {
		case err == nil && status == http.StatusOK:
			return c.succeed(ctx)
		case err == nil && status == http.StatusForbidden:
			if !unclear {
				c.dropInvite(ctx) // the control plane never took this link
			}
			if unclear || earlier == c.hash {
				return c.succeed(ctx)
			}
			return errRefused
		case err != nil || status >= http.StatusInternalServerError || status/100 == 2:
			unclear = true
			if err := c.setMeta(context.WithoutCancel(ctx), c.cfg.DB, metaUnclearHash, c.hash); err != nil {
				return err
			}
		}
		// The status and the error's type only: the body and the error text stay out.
		c.log.Warn("hosted: first contact not accepted", "try", try+1, "status", status, "error_type", fmt.Sprintf("%T", err))
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if try == len(retryWaits) || !clk.Now().Add(retryWaits[try]).Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-clk.After(retryWaits[try]):
		}
	}
	if !unclear {
		c.dropInvite(ctx)
	}
	return errNoAnswer
}

// post is one try; the status is 0 when there is no answer.
func (c *Call) post(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+bootstrapPath, bytes.NewReader(c.body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxAnswer)) // nothing in it is needed
	return res.StatusCode, nil
}

// succeed remembers the token's hash and the control plane's address in one transaction.
func (c *Call) succeed(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx) // the answer is in: a shutdown must not lose it
	tx, err := c.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("hosted: begin: %w", err)
	}
	defer tx.Rollback()
	if err := c.setMeta(ctx, tx, metaTokenHash, c.hash); err != nil {
		return err
	}
	if err := c.setMeta(ctx, tx, MetaControlURL, c.origin); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, metaUnclearHash); err != nil {
		return fmt.Errorf("hosted: clear %s: %w", metaUnclearHash, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("hosted: commit: %w", err)
	}
	c.log.Info("hosted: first contact done")
	return nil
}

// dropInvite deletes the invite of a link nobody received.
func (c *Call) dropInvite(ctx context.Context) {
	err := c.cfg.Invites.Revoke(context.WithoutCancel(ctx), c.inviteID)
	if err != nil && !errors.Is(err, invite.ErrNotFound) {
		c.log.Warn("hosted: unused pairing invite not deleted", "invite_id", c.inviteID, "error_type", fmt.Sprintf("%T", err))
	}
}

// meta returns the value of key, "" when it is not set.
func (c *Call) meta(ctx context.Context, key string) (string, error) {
	var v string
	err := c.cfg.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("hosted: read %s: %w", key, err)
	}
	return v, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (c *Call) setMeta(ctx context.Context, db execer, key, value string) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		return fmt.Errorf("hosted: store %s: %w", key, err)
	}
	return nil
}
