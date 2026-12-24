package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sync"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

func init() {
	Register(Module{Name: "member", Order: OrderMember, Init: initMember})
	Register(Module{Name: "member-removals", Order: orderMemberRemovals, Init: initMemberRemovals})
}

// ctlSwitch is feature.Set.Wrap for a control command: with switch k off the command is
// refused and h never runs.
func ctlSwitch(features *feature.Set, k feature.Key, h ctl.Handler) ctl.Handler {
	if features.On(k) {
		return h
	}
	return func(context.Context, json.RawMessage) (any, error) {
		return nil, &ctl.Error{Code: "unavailable", Message: "This feature is turned off on this server."}
	}
}

// initMember registers pair.complete and the device and member methods, and provides the
// noise.PairTokens service the core handshake redeems pairing tokens with, plus the
// *member.Service. member.update, member.remove and the owner transfer control command are
// behind the teams switch. It also sets what a removal ends (endMemberWork).
func initMember(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	srv, ok3 := Lookup[*identity.Server](d)
	n, ok4 := Lookup[rpc.Notifier](d)
	reg, ok5 := Lookup[*conn.Registry](d)
	features, ok6 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return errors.New("daemon: the member module needs the services of the core module")
	}
	rec, ok := Lookup[audit.Recorder](d)
	if !ok || rec == nil {
		return errors.New("daemon: the member module needs the audit recorder")
	}
	clk := clock.Real{}
	invites := invite.New(invite.Config{DB: db, Clock: clk, Logger: d.Log})
	svc := member.New(member.Config{
		DB: db, Server: srv, Notifier: n, Clock: clk, Logger: d.Log, Invites: invites, Conns: reg, Audit: rec,
		DataDir: d.Layout.Data,
		Push:    func() (member.PushRegistrar, bool) { return Lookup[member.PushRegistrar](d) },
		Link:    func(token string) (string, error) { return pairingURI(d, db, srv, token) },
	})
	svc.OnRemoved(func(ctx context.Context, memberID string) {
		endMemberWork(context.WithoutCancel(ctx), d, db, memberID)
	})
	router.Register("pair.complete", svc.PairComplete)
	router.Register("device.invite", svc.DeviceInvite)
	router.Register("device.list", svc.DeviceList)
	router.Register("device.revoke", svc.DeviceRevoke, rpc.OwnDevice(svc.DeviceMember))
	router.Register("member.invite", svc.MemberInvite)
	router.Register("member.list", svc.MemberList)
	router.Register("member.update", features.Wrap(feature.Teams, svc.MemberUpdate))
	router.Register("member.remove", features.Wrap(feature.Teams, svc.MemberRemove))
	return errors.Join(
		HandleCtl(d, member.CtlTransfer, ctlSwitch(features, feature.Teams, svc.CtlOwnerTransfer)),
		Provide(d, svc),
		Provide[noise.PairTokens](d, invites),
	)
}

// orderMemberRemovals is after every module a removal needs and before the parked sessions
// are resumed, so that no session of a removed member starts again.
const orderMemberRemovals = orderSessionResume - 1

// initMemberRemovals finishes the removals an earlier run left unfinished, with the teams
// switch on. A removal that still fails stays pending and never fails the start.
func initMemberRemovals(d *Deps) error {
	features, ok1 := Lookup[*feature.Set](d)
	svc, ok2 := Lookup[*member.Service](d)
	if !ok1 || !ok2 || !features.On(feature.Teams) {
		return nil
	}
	if err := svc.FinishRemovals(context.Background()); err != nil {
		d.Log.Warn("removals of members not finished", "error_type", fmt.Sprintf("%T", err))
	}
	return nil
}

// endMemberWork ends what a removed member still has running: first their sessions, whose
// worktrees and branches stay, then their services, then their other terminals. The services
// are looked up at call time, and one that is missing or switched off is skipped. A failure
// is logged and stops nothing else; the member service sees what is left.
func endMemberWork(ctx context.Context, d *Deps, db *sql.DB, memberID string) {
	warn := func(what string, err error, args ...any) {
		d.Log.Warn(what, append([]any{"member_id", memberID, "error_type", fmt.Sprintf("%T", err)}, args...)...)
	}
	// All at once: each process may take its grace period to end.
	var wg sync.WaitGroup
	if sessions, ok := liveSessions(d); ok {
		list, err := sessions.Active(ctx, "")
		if err != nil {
			warn("sessions of a removed member not read", err)
		}
		for _, v := range list {
			if v.MemberID != memberID {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := sessions.End(ctx, v.ID); err != nil {
					warn("session of a removed member not ended", err, "session_id", v.ID)
				}
			}()
		}
		wg.Wait()
	}

	// Services go through their supervisor, which would restart one whose terminal is closed.
	if services, ok := Lookup[*service.Service](d); ok {
		if err := services.StopMember(ctx, memberID); err != nil {
			warn("services of a removed member not stopped", err)
		}
	}

	terminals, ok := Lookup[*terminal.Manager](d)
	if !ok {
		return
	}
	ids, err := memberTerminals(ctx, db, memberID)
	if err != nil {
		warn("terminals of a removed member not read", err)
	}
	caller := terminal.Caller{MemberID: memberID, Role: rpc.RoleMember}
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := terminals.Close(ctx, caller, id); err != nil {
				warn("terminal of a removed member not closed", err, "terminal_id", id)
			}
		}()
	}
	wg.Wait()
}

// memberTerminals returns the running shell, login and action terminals of a member.
func memberTerminals(ctx context.Context, db *sql.DB, memberID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM terminals
		WHERE member_id = ? AND state = 'running' AND kind IN ('shell', 'login', 'action')`, memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// pairingURI is the PROTOCOL 2.5 pairing string of token for this server: its keys, its
// name and the configured relay. The config is read at call time, so a changed relay_url
// applies to the next invite.
func pairingURI(d *Deps, db *sql.DB, srv *identity.Server, token string) (string, error) {
	cfg, err := config.Load(d.Layout.Config)
	if errors.Is(err, fs.ErrNotExist) {
		cfg.RelayURL, err = brand.DefaultRelayURL, nil
	}
	if err != nil {
		return "", err
	}
	relays := cfg.Relays() // one relay= per URL, in the configured order (PROTOCOL 2.5)
	var direct string      // the public host comes from direct_domain in every direct mode (D-57)
	if cfg.DirectDomain != "" {
		direct = "wss://" + cfg.DirectDomain
	}
	return member.PairingURI(token, srv.NoisePublic(), srv.SignPublic(), serverName(db), relays, direct)
}
