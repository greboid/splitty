package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/group"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

// linkGuest serves POST /guests/{id}/link: turn a guest into the person with
// the given email. If they have an account the guest is merged into it;
// otherwise they get an invite link that takes over the guest when claimed.
func (s *Server) linkGuest(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	dbError := func(err error) {
		slog.Error("link guest", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	guest, err := s.Users.ByID(id)
	if err != nil && !errors.Is(err, user.ErrNotFound) {
		dbError(err)
		return
	}
	shared, elsewhere, accessErr := s.Groups.GuestAccess(u.ID, id)
	if accessErr != nil {
		dbError(accessErr)
		return
	}
	if err != nil || !guest.IsGuest || !shared {
		s.notFound(w, r)
		return
	}

	// back is the page the form was on, for whoever the guest ends up as.
	back := func(friendID int64) string {
		if groupID, err := strconv.ParseInt(r.PostFormValue("group"), 10, 64); err == nil && groupID > 0 {
			return fmt.Sprintf("/groups/%d/settings", groupID)
		}
		if friendID == u.ID {
			return "/friends"
		}
		return fmt.Sprintf("/friends/%d", friendID)
	}
	fail := func(msg string) { redirectFlash(w, r, back(guest.ID), msg, "error") }

	email := strings.ToLower(strings.TrimSpace(r.PostFormValue("email")))
	if !strings.Contains(email, "@") {
		fail("Enter the email address of the person to link " + guest.Name + " to.")
		return
	}
	// Linking gives the other person everything the guest is in.
	if elsewhere {
		fail(guest.Name + " is also in groups or expenses you're not part of, so you can't link them.")
		return
	}

	target, err := s.Users.ByEmail(email)
	found := err == nil
	if err != nil && !errors.Is(err, user.ErrNotFound) {
		dbError(err)
		return
	}

	if found && target.ID != guest.ID {
		groups, err := s.Groups.ForUser(guest.ID)
		if err != nil {
			dbError(err)
			return
		}
		err = s.Groups.MergeGuest(guest.ID, target.ID)
		if errors.Is(err, group.ErrSharedLedger) {
			fail(fmt.Sprintf("%s and %s have direct expenses with each other, so they can't be the same person.", guest.Name, target.Name))
			return
		}
		if err != nil {
			dbError(err)
			return
		}
		for _, g := range groups {
			s.Activity.Append(g.ID, 0, u.ID, activity.GuestLinked,
				fmt.Sprintf("%s linked the guest %s to %s", u.Name, guest.Name, target.Name))
		}
		if !target.IsGuest {
			redirectFlash(w, r, back(target.ID), fmt.Sprintf("%s is now linked to %s's account.", guest.Name, target.Name), "ok")
			return
		}
		guest = target // an invited person who hasn't joined yet
	} else if !found {
		if guest.Email != "" {
			if err := s.Invites.RevokeEmail(guest.Email, 0, u.ID); err != nil {
				dbError(err)
				return
			}
		}
		if err := s.Users.SetEmail(guest.ID, email); err != nil {
			dbError(err)
			return
		}
	}

	token, err := s.replaceFriendInvite(email, u.ID)
	if err != nil {
		dbError(err)
		return
	}
	render.RedirectInvite(w, r, back(guest.ID), email, token)
}
