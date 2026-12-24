package rpc

import (
	"slices"
	"testing"
)

// F-27: who receives each event. The table is written by hand: an event of the schema
// without a row fails the test until a person decides who gets it.

const (
	f27AudA = "01J0000000000000000000000A" // the project of the member under test
	f27AudB = "01J0000000000000000000000B" // the project that member has no access to
)

// f27AudCallers are the connections an event can meet. Every device is its member's own.
func f27AudCallers() map[string]*s15bCaller {
	c := func(role Role, member string, projects ...string) *s15bCaller {
		out := &s15bCaller{role: role, member: member, device: "device-of-" + member, projects: map[string]bool{}}
		for _, p := range projects {
			out.projects[p] = true
		}
		return out
	}
	revoked := c(RoleMember, "revoked", f27AudA, f27AudB)
	revoked.revoked = true
	pairing := c(RoleMember, "pairing", f27AudA, f27AudB)
	pairing.pairing = true
	return map[string]*s15bCaller{
		"owner":     c(RoleOwner, "owner"),
		"admin":     c(RoleAdmin, "admin"),
		"member-a":  c(RoleMember, "member-a", f27AudA),
		"member-b":  c(RoleMember, "member-b", f27AudB),
		"viewer-a":  c(RoleViewer, "viewer-a", f27AudA),
		"revoked":   revoked,
		"pairing":   pairing,
		"subject-a": c(RoleMember, "subject", f27AudA), // the member an event is about
	}
}

type f27AudRow struct {
	event, variant string
	to             Audience
	want           []string // every caller that receives it
}

func f27AudRows() []f27AudRow {
	var rows []f27AudRow
	// Events of a project reach the members with access to it, and the owner and admins.
	for _, event := range []string{
		"action.finished", "approval.requested", "approval.resolved", "landing.updated",
		"service.updated", "session.event", "session.updated",
	} {
		rows = append(rows,
			f27AudRow{event, "project A", Audience{Kind: AudienceProject, ProjectID: f27AudA},
				[]string{"owner", "admin", "member-a", "viewer-a", "subject-a"}},
			f27AudRow{event, "project B", Audience{Kind: AudienceProject, ProjectID: f27AudB},
				[]string{"owner", "admin", "member-b"}},
		)
	}
	return append(rows,
		f27AudRow{"server.notice", "", Audience{Kind: AudienceAdmins}, []string{"owner", "admin"}},
		f27AudRow{"member.updated", "", Audience{Kind: AudienceMemberAndAdmins, MemberID: "subject"},
			[]string{"owner", "admin", "subject-a"}},
		f27AudRow{"device.revoked", "", Audience{Kind: AudienceDeviceAndAdmins, DeviceID: "device-of-subject"},
			[]string{"owner", "admin", "subject-a"}},
		// The device that was revoked learns of it, although it is revoked by then.
		f27AudRow{"device.revoked", "the revoked device", Audience{Kind: AudienceDeviceAndAdmins, DeviceID: "device-of-revoked"},
			[]string{"owner", "admin", "revoked"}},
		f27AudRow{"integration.updated", "member scope", Audience{Kind: AudienceMember, MemberID: "subject"},
			[]string{"subject-a"}},
		f27AudRow{"integration.updated", "server scope", Audience{Kind: AudienceAdmins}, []string{"owner", "admin"}},
		f27AudRow{"job.progress", "", Audience{Kind: AudienceMember, MemberID: "subject"}, []string{"subject-a"}},
	)
}

func TestF27_2_everyEventHasAnAudienceAndReachesOnlyIt(t *testing.T) {
	rows := f27AudRows()
	for _, event := range EventNames() {
		if !slices.ContainsFunc(rows, func(r f27AudRow) bool { return r.event == event }) {
			t.Errorf("event %s has no row", event)
		}
	}
	for _, row := range rows {
		if !slices.Contains(EventNames(), row.event) {
			t.Errorf("row %s is no event of the schema", row.event)
		}
		for name, c := range f27AudCallers() {
			want := slices.Contains(row.want, name)
			if got := row.to.Includes(c); got != want {
				t.Errorf("event %s %s, caller %s: expected received=%t, actual %t", row.event, row.variant, name, want, got)
			}
		}
	}
}
