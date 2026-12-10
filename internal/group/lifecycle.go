package group

// Group settings: renaming, archiving, leaving, removing members, deleting.

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

// ErrUnsettled means a member still has a balance in the group.
var ErrUnsettled = errors.New("member has an outstanding balance")

// RemoveMember ends a membership, provided the member's balance is zero.
// Their past expenses stay.
func (s *Store) RemoveMember(groupID, userID int64) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`
		DELETE FROM memberships WHERE group_id = ? AND user_id = ? AND 0 = (
			SELECT COALESCE(SUM(es.paid - es.owed), 0)
			FROM expense_shares es JOIN expenses e ON e.id = es.expense_id
			WHERE e.group_id = ? AND e.deleted_at IS NULL AND es.user_id = ?)`,
		groupID, userID, groupID, userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrUnsettled
	}
	if _, err := tx.Exec(`DELETE FROM expense_drafts WHERE group_id = ? AND user_id = ?`, groupID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SetArchived(groupID int64, archived bool) error {
	var at any
	if archived {
		at = time.Now()
	}
	_, err := s.DB.Exec(`UPDATE groups SET archived_at = ? WHERE id = ?`, at, groupID)
	return err
}

// Delete hides the group from everyone and cancels its pending invites.
func (s *Store) Delete(groupID int64) error {
	if _, err := s.DB.Exec(`DELETE FROM invites WHERE group_id = ? AND accepted_by IS NULL`, groupID); err != nil {
		return err
	}
	_, err := s.DB.Exec(`UPDATE groups SET deleted_at = ? WHERE id = ?`, time.Now(), groupID)
	return err
}

// LinkForm is the data for the _link_guest template. GroupID is 0 on the
// friend page.
type LinkForm struct {
	GuestID int64
	GroupID int64
	Name    string
	Email   string
}

type settingsMember struct {
	User  user.User
	IsYou bool
	Net   int64
	Link  LinkForm
}

type settingsPage struct {
	render.Common
	Group     Group
	Members   []settingsMember
	YourNet   int64
	CanDelete bool
	Activity  []activity.Entry
}

func settingsURL(id int64) string { return groupURL(id) + "/settings" }

// memberGroup resolves {id} to a group (not a direct ledger) the user is in.
func (h *Handlers) memberGroup(w http.ResponseWriter, r *http.Request) (Group, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.notFound(w, r)
		return Group{}, false
	}
	g, err := h.Store.ByID(id)
	if err == nil && g.Kind == KindGroup {
		var ok bool
		if ok, err = h.Store.IsMember(id, h.currentUser(r).ID); ok {
			return g, true
		}
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		h.dbError(w, "load group", err)
		return Group{}, false
	}
	h.notFound(w, r)
	return Group{}, false
}

func (h *Handlers) dbError(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "error", err)
	http.Error(w, "database error", http.StatusInternalServerError)
}

// mayDelete allows the group's creator or, once they have left, any member.
func mayDelete(g Group, userID int64, members []user.User) bool {
	for _, m := range members {
		if m.ID == g.CreatedBy {
			return userID == g.CreatedBy
		}
	}
	return true
}

// SettingsPage serves GET /groups/{id}/settings.
func (h *Handlers) SettingsPage(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	g, ok := h.memberGroup(w, r)
	if !ok {
		return
	}
	members, err := h.Store.Members(g.ID)
	if err != nil {
		h.dbError(w, "group members", err)
		return
	}
	rows, err := h.Expenses.BalanceRows(g.ID)
	if err != nil {
		h.dbError(w, "group balances", err)
		return
	}
	net := map[int64]int64{}
	for _, br := range rows {
		net[br.UserID] += br.Paid - br.Owed
	}

	page := settingsPage{Common: h.common(r, u), Group: g, YourNet: net[u.ID], CanDelete: mayDelete(g, u.ID, members)}
	for _, m := range members {
		page.Members = append(page.Members, settingsMember{
			User: m, IsYou: m.ID == u.ID, Net: net[m.ID],
			Link: LinkForm{GuestID: m.ID, GroupID: g.ID, Name: m.Name, Email: m.Email},
		})
	}
	if page.Activity, err = h.Activity.ForGroup(g.ID, 30); err != nil {
		h.dbError(w, "group activity", err)
		return
	}
	h.Render.Render(w, http.StatusOK, "group-settings.html", page)
}

// Archive serves POST /groups/{id}/archive and /unarchive.
func (h *Handlers) Archive(archive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := h.currentUser(r)
		g, ok := h.memberGroup(w, r)
		if !ok {
			return
		}
		if g.Archived != archive {
			if err := h.Store.SetArchived(g.ID, archive); err != nil {
				h.dbError(w, "archive group", err)
				return
			}
			verb := "archived"
			if !archive {
				verb = "unarchived"
			}
			h.Activity.Append(g.ID, 0, u.ID, activity.GroupChanged, u.Name+" "+verb+" "+g.Name)
		}
		http.Redirect(w, r, groupURL(g.ID), http.StatusSeeOther)
	}
}

// Leave serves POST /groups/{id}/leave.
func (h *Handlers) Leave(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	g, ok := h.memberGroup(w, r)
	if !ok {
		return
	}
	members, err := h.Store.Members(g.ID)
	if err != nil {
		h.dbError(w, "group members", err)
		return
	}
	others := false
	for _, m := range members {
		others = others || m.ID != u.ID && !m.IsGuest
	}
	if !others {
		redirectFlash(w, r, settingsURL(g.ID), "Nobody else here has an account, so the group would be lost. Delete it instead.", "error")
		return
	}
	err = h.Store.RemoveMember(g.ID, u.ID)
	if errors.Is(err, ErrUnsettled) {
		redirectFlash(w, r, settingsURL(g.ID), "Settle your balance before leaving.", "error")
		return
	}
	if err != nil {
		h.dbError(w, "leave group", err)
		return
	}
	h.Activity.Append(g.ID, 0, u.ID, activity.MemberLeft, u.Name+" left "+g.Name)
	redirectFlash(w, r, "/groups", "You have left "+g.Name+".", "ok")
}

// RemoveMember serves POST /groups/{id}/members/{user}/remove.
func (h *Handlers) RemoveMember(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	g, ok := h.memberGroup(w, r)
	if !ok {
		return
	}
	memberID, err := strconv.ParseInt(r.PathValue("user"), 10, 64)
	if err != nil || memberID == u.ID {
		h.notFound(w, r) // leaving has its own checks
		return
	}
	member, err := h.Users.ByID(memberID)
	if err == nil {
		ok, err = h.Store.IsMember(g.ID, memberID)
	}
	if errors.Is(err, user.ErrNotFound) || err == nil && !ok {
		h.notFound(w, r)
		return
	}
	if err == nil {
		err = h.Store.RemoveMember(g.ID, memberID)
	}
	if errors.Is(err, ErrUnsettled) {
		redirectFlash(w, r, settingsURL(g.ID), member.Name+" still has a balance here. Settle it before removing them.", "error")
		return
	}
	if err != nil {
		h.dbError(w, "remove member", err)
		return
	}
	h.Activity.Append(g.ID, 0, u.ID, activity.MemberLeft, fmt.Sprintf("%s removed %s from %s", u.Name, member.Name, g.Name))
	redirectFlash(w, r, settingsURL(g.ID), member.Name+" has been removed from the group.", "ok")
}

// DeleteGroup serves POST /groups/{id}/delete. The group's name must be typed
// to confirm.
func (h *Handlers) DeleteGroup(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	g, ok := h.memberGroup(w, r)
	if !ok {
		return
	}
	members, err := h.Store.Members(g.ID)
	if err != nil {
		h.dbError(w, "group members", err)
		return
	}
	if !mayDelete(g, u.ID, members) {
		redirectFlash(w, r, settingsURL(g.ID), "Only the person who created the group can delete it.", "error")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostFormValue("confirm")), strings.TrimSpace(g.Name)) {
		redirectFlash(w, r, settingsURL(g.ID), "The name didn't match, so the group was not deleted.", "error")
		return
	}
	if err := h.Store.Delete(g.ID); err != nil {
		h.dbError(w, "delete group", err)
		return
	}
	slog.Info("group deleted", "group", g.ID, "by", u.ID)
	redirectFlash(w, r, "/groups", g.Name+" has been deleted.", "ok")
}
