package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
)

// orderPushSettings starts the settings module just before OrderPush, which the sender
// module (S41) uses; both only need the core services.
const orderPushSettings = OrderPush - 10

func init() {
	Register(Module{Name: "push-settings", Order: orderPushSettings, Init: initPushSettings})
	Register(Module{Name: "push", Order: OrderPush, Init: initPush})
}

// initPushSettings registers notify.settings.get, notify.settings.set and
// device.push.register, and provides the *push.Service.
func initPushSettings(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the push settings module needs the services of the core module")
	}
	svc := push.New(push.Config{DB: db, Logger: d.Log})
	router.Register("notify.settings.get", svc.NotifySettingsGet)
	router.Register("notify.settings.set", svc.NotifySettingsSet)
	router.Register("device.push.register", svc.DevicePushRegister)
	return Provide(d, svc)
}

// initPush starts the push sender against the brand's gateway (config.json has no gateway
// key) and provides it twice: as the member.PushRegistrar a device revoke uses, and as the
// *push.Notifier for the producers of later milestones. Shutdown drops what is queued.
func initPush(d *Deps) error {
	db, ok1 := Lookup[*sql.DB](d)
	srv, ok2 := Lookup[*identity.Server](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the push module needs the services of the core module")
	}
	n, err := push.NewNotifier(push.NotifierConfig{DB: db, Server: srv, Clock: clock.Real{}, Logger: d.Log})
	if err != nil {
		return err
	}
	d.OnStop(n.Close)
	return errors.Join(Provide[member.PushRegistrar](d, n), Provide(d, n))
}
