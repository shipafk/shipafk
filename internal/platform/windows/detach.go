package windows

import (
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/platform"
)

// OnDemandTaskXML returns the Task Scheduler XML of the on-demand task that runs spec for
// userID (the update helper, F-05, D-56): the daemon task's principal, no trigger, a second
// /Run ignored while an instance runs, stopped after 15 minutes (longer than the helper's own
// bounded lifetime), no battery conditions, hidden.
func OnDemandTaskXML(spec platform.DetachSpec, userID string) (string, error) {
	user, command, arguments, err := execParts(spec.Program, spec.Args, userID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(onDemandTemplate, user, command, arguments), nil
}

const onDemandTemplate = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Principals>
    <Principal id="Author">
      <UserId>%s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT15M</ExecutionTimeLimit>
    <Hidden>true</Hidden>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>%s
    </Exec>
  </Actions>
</Task>
`

// StartDetached registers spec as an on-demand task and runs it. The Task Scheduler starts
// the instance, so it is in no job object of the daemon's and survives the daemon task's
// /End. A running helper is refused; a running instance is never ended here.
func (m *ServiceManager) StartDetached(spec platform.DetachSpec) error {
	if err := checkName(spec.Name); err != nil {
		return err
	}
	text, err := OnDemandTaskXML(spec, m.c.UserID)
	if err != nil {
		return err
	}
	st, err := m.Status(spec.Name)
	if err != nil {
		return err
	}
	if st.Running {
		return errors.New("windows platform: the update helper task is already running")
	}
	if err := m.create(spec.Name, text); err != nil {
		return err
	}
	return m.do("/Run", "/TN", spec.Name)
}
