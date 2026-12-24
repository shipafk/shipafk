package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"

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
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

func init() { Register(Module{Name: "member", Order: OrderMember, Init: initMember}) }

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
// behind the teams switch.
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
		Push: func() (member.PushRegistrar, bool) { return Lookup[member.PushRegistrar](d) },
		Link: func(token string) (string, error) { return pairingURI(d, db, srv, token) },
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
