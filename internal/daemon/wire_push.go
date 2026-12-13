package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
)

// orderPushSettings starts the settings module just before OrderPush, which stays free for
// the sender module (S41); both only need the core services.
const orderPushSettings = OrderPush - 10

func init() {
	Register(Module{Name: "push-settings", Order: orderPushSettings, Init: initPushSettings})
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
