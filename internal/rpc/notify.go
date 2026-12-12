package rpc

import "context"

// AudienceKind is who receives an event (EVENT-AUDIENCE).
type AudienceKind int

// The EVENT-AUDIENCE recipient rules: project events to AudienceProject,
// server events to AudienceAdmins, member.updated to AudienceMemberAndAdmins,
// device.revoked to AudienceDeviceAndAdmins, integration.updated to
// AudienceMember (member scope) or AudienceAdmins (server scope).
const (
	AudienceProject         AudienceKind = iota + 1 // devices of members with access to ProjectID
	AudienceAdmins                                  // devices of the owner and admins
	AudienceMember                                  // devices of MemberID only
	AudienceMemberAndAdmins                         // devices of MemberID plus admins
	AudienceDeviceAndAdmins                         // DeviceID plus admins
)

// Audience is the recipients of one event.
type Audience struct {
	Kind      AudienceKind
	ProjectID string
	MemberID  string
	DeviceID  string
}

// Includes reports whether the connection of c receives an event sent to a.
// Only paired, unrevoked devices with a role receive events, except that the
// device named by AudienceDeviceAndAdmins receives its own device.revoked.
func (a Audience) Includes(c Caller) bool {
	if a.Kind == AudienceDeviceAndAdmins && c != nil && !c.Pairing() && a.DeviceID != "" && c.DeviceID() == a.DeviceID {
		return true
	}
	if liveCaller(c) == nil {
		return false
	}
	admin := c.Role() >= RoleAdmin
	ownMember := a.MemberID != "" && c.MemberID() == a.MemberID
	switch a.Kind {
	case AudienceProject:
		return ProjectAccess(c, a.ProjectID) == nil
	case AudienceAdmins, AudienceDeviceAndAdmins:
		return admin
	case AudienceMember:
		return ownMember
	case AudienceMemberAndAdmins:
		return admin || ownMember
	}
	return false
}

// Notifier sends a schema event to every connection in an audience.
type Notifier interface {
	Notify(ctx context.Context, event string, params any, to Audience)
}
