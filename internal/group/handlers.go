package group

// Page handlers: list/create groups, the group detail page (balances,
// expenses, members, invites, activity, settle-up), member management and
// settings.

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/balance"
	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/money"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

type Handlers struct {
	Store    *Store
	Users    *user.Store
	Expenses *expense.Store
	Activity *activity.Store
	Invites  *auth.InviteStore
	Render   *render.Renderer
}

func (h *Handlers) currentUser(r *http.Request) *user.User { return auth.UserFrom(r) }

func (h *Handlers) common(r *http.Request, u *user.User) render.Common {
	return h.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest})
}

type debtView struct {
	FromName  string
	ToName    string
	FromYou   bool
	ToYou     bool
	Amount    int64
	SettleURL string
}

type memberRow struct {
	User    user.User
	Net     int64 // member's net position in the group
	YouOwe  int64 // current user owes this member
	OwesYou int64 // this member owes the current user
	IsYou   bool
	Left    bool // no longer a member, but has a balance
}

type groupPage struct {
	render.Common
	Group      Group
	Members    []memberRow
	Debts      []debtView
	Receipt    Receipt
	Current    int // members who haven't left
	Pending    []auth.Invite
	CanSettle  bool
	Settle     SettleForm
	TotalSpend int64
	DraftID    string // the current user's unfinished expense draft, if any
	SettleURL  string
	Suggested  []string // labels of people who could be added
	Activity   []activity.Entry
}

// balanceExpenses converts stored expenses to the balance engine's shape.
// BalanceExpenses converts stored expenses to the balance engine shape;
// exported for the server package (friend ledgers, CSV).
func BalanceExpenses(expenses []expense.Expense) []balance.Expense {
	out := make([]balance.Expense, len(expenses))
	for i, e := range expenses {
		shares := make([]balance.Share, len(e.Shares))
		for j, s := range e.Shares {
			shares[j] = balance.Share{ExpenseID: e.ID, UserID: s.UserID, Paid: s.Paid, Owed: s.Owed}
		}
		out[i] = balance.Expense{ID: e.ID, IsPayment: e.IsPayment, Shares: shares}
	}
	return out
}

func nameMap(members []user.User) map[int64]string {
	m := make(map[int64]string, len(members))
	for _, u := range members {
		m[u.ID] = u.Name
	}
	return m
}

// List serves GET /groups.
func (h *Handlers) List(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	groups, err := h.Store.ForUser(u.ID)
	if err != nil {
		slog.Error("list groups", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	type groupRow struct {
		Group   Group
		YourNet int64
		Members int
	}
	var rows, archived []groupRow
	for _, g := range groups {
		row := groupRow{Group: g}
		if brows, err := h.Expenses.BalanceRows(g.ID); err == nil {
			for _, br := range brows {
				if br.UserID == u.ID {
					row.YourNet += br.Paid - br.Owed
				}
			}
		}
		ids, err := h.Store.MemberIDs(g.ID)
		if err != nil {
			slog.Error("count members", "error", err)
		}
		row.Members = len(ids)
		if g.Archived {
			archived = append(archived, row)
		} else {
			rows = append(rows, row)
		}
	}
	h.Render.Render(w, http.StatusOK, "groups.html", struct {
		render.Common
		Groups   []groupRow
		Archived []groupRow
	}{Common: h.common(r, u), Groups: rows, Archived: archived})
}

// Create serves POST /groups.
func (h *Handlers) Create(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		redirectFlash(w, r, "/groups", "Please give the group a name.", "error")
		return
	}
	g, err := h.Store.Create(name, KindGroup, u.ID)
	if err != nil {
		slog.Error("create group", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if err := h.Store.AddMember(g.ID, u.ID); err != nil {
		slog.Error("add creator membership", "error", err)
	}
	h.Activity.Append(g.ID, 0, u.ID, activity.GroupCreated, u.Name+" created the group "+g.Name)
	http.Redirect(w, r, fmt.Sprintf("/groups/%d", g.ID), http.StatusSeeOther)
}

// Detail serves GET /groups/{id}.
func (h *Handlers) Detail(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.notFound(w, r)
		return
	}
	g, err := h.Store.ByID(id)
	if errors.Is(err, ErrNotFound) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		slog.Error("load group", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	ok, err := h.Store.IsMember(g.ID, u.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if !ok {
		h.notFound(w, r)
		return
	}

	// Direct ledgers live on the friend page. Redirecting here covers every
	// link and redirect that only knows the group id.
	if g.IsDirect() {
		h.redirectToFriend(w, r, g.ID, u.ID)
		return
	}

	members, err := h.Store.Members(g.ID)
	if err != nil {
		slog.Error("group members", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	expenses, err := h.Expenses.ListForGroup(g.ID)
	if err != nil {
		slog.Error("group expenses", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}

	bexp := BalanceExpenses(expenses)
	net := balance.Net(bexp)
	pairwise := balance.Pairwise(bexp)
	people, err := h.Expenses.People(g.ID)
	if err != nil {
		slog.Error("group people", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	names := nameMap(people)
	isMember := nameMap(members)
	for _, p := range people {
		// Editing an old expense can give someone who left a balance again.
		if _, ok := isMember[p.ID]; !ok && net[p.ID] != 0 {
			members = append(members, p)
		}
	}

	page := groupPage{Common: h.common(r, u), Group: g, Current: len(isMember)}
	for _, e := range expenses {
		if !e.IsPayment {
			page.TotalSpend += e.Total()
		}
	}

	for _, m := range members {
		row := memberRow{User: m, Net: net[m.ID], IsYou: m.ID == u.ID}
		_, current := isMember[m.ID]
		row.Left = !current
		// Pairwise position between the current user and this member.
		for _, d := range pairwise {
			if d.From == u.ID && d.To == m.ID {
				row.YouOwe = d.Amount
			}
			if d.From == m.ID && d.To == u.ID {
				row.OwesYou = d.Amount
			}
		}
		page.Members = append(page.Members, row)
	}

	debts := balance.Simplify(bexp)
	for _, d := range debts {
		page.Debts = append(page.Debts, debtView{
			FromName: names[d.From], ToName: names[d.To], Amount: d.Amount,
			FromYou: d.From == u.ID, ToYou: d.To == u.ID, SettleURL: SettleURL(g.ID, d),
		})
	}

	page.Receipt = NewReceipt(expenses, names, u.ID, r.URL.Query().Has("all"))

	page.Pending, err = h.Invites.PendingForGroup(g.ID)
	if err != nil {
		slog.Error("pending invites", "error", err)
	}
	if page.Activity, err = h.Activity.ForGroup(g.ID, 30); err != nil {
		slog.Error("group activity", "error", err)
	}
	known, err := h.Store.KnownPeople(u.ID)
	if err != nil {
		slog.Error("known people", "error", err)
	}
	for _, p := range known {
		if _, ok := isMember[p.User.ID]; !ok {
			page.Suggested = append(page.Suggested, p.Label)
		}
	}
	page.SettleURL = YourSettleURL(g.ID, u.ID, debts)
	page.CanSettle = len(page.Members) > 1
	page.Settle = NewSettleForm(g.ID, u.ID, members, debts, r.URL.Query())
	// Only surface drafts that hold something: a blank draft is just the
	// remnant of an aborted "Add expense" click.
	if d, found, err := h.Expenses.FindDraft(u.ID, g.ID); err != nil {
		slog.Error("find draft", "error", err)
	} else if found && d.HasContent() {
		page.DraftID = d.ID
	}

	h.Render.Render(w, http.StatusOK, "group.html", page)
}

func (h *Handlers) redirectToFriend(w http.ResponseWriter, r *http.Request, groupID, userID int64) {
	ids, err := h.Store.MemberIDs(groupID)
	if err != nil {
		slog.Error("direct ledger members", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	for _, id := range ids {
		if id != userID {
			dest := url.URL{Path: fmt.Sprintf("/friends/%d", id), RawQuery: r.URL.RawQuery}
			http.Redirect(w, r, dest.String(), http.StatusSeeOther)
			return
		}
	}
	h.notFound(w, r)
}

// AddMember serves POST /groups/{id}/members. A suggested person is added as
// they are. Otherwise there are three cases: an email that
// belongs to an existing account joins straight away; an unknown email gets
// an invite link; anything else is treated as a name-only guest member.
func (h *Handlers) AddMember(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.notFound(w, r)
		return
	}
	g, err := h.Store.ByID(id)
	if err != nil || g.Kind != KindGroup {
		h.notFound(w, r)
		return
	}
	if ok, _ := h.Store.IsMember(g.ID, u.ID); !ok {
		h.notFound(w, r)
		return
	}

	ident := strings.TrimSpace(r.PostFormValue("identity"))
	if ident == "" {
		redirectFlash(w, r, groupURL(g.ID), "Enter a name or email.", "error")
		return
	}

	back := groupURL(g.ID)
	known, isKnown, err := h.Store.KnownPerson(u.ID, ident)
	if err != nil {
		h.dbError(w, "known people", err)
		return
	}
	if isKnown {
		if err := h.Store.AddMember(g.ID, known.ID); err != nil {
			h.dbError(w, "add member", err)
			return
		}
		h.Activity.Append(g.ID, 0, u.ID, activity.MemberAdded, known.Name+" was added to "+g.Name)
		redirectFlash(w, r, back, known.Name+" has been added to the group.", "ok")
		return
	}
	if strings.Contains(ident, "@") {
		if existing, err := h.Users.ByEmail(ident); err == nil && !existing.IsGuest {
			if err := h.Store.AddMember(g.ID, existing.ID); err != nil {
				http.Error(w, "database error", http.StatusInternalServerError)
				return
			}
			h.Activity.Append(g.ID, 0, u.ID, activity.MemberAdded, existing.Name+" was added to "+g.Name)
			redirectFlash(w, r, back, existing.Name+" has been added to the group.", "ok")
			return
		}
		email := strings.ToLower(ident)
		if err := h.Invites.RevokeEmail(email, g.ID, u.ID); err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		token, err := h.Invites.Create(email, g.ID, u.ID)
		if err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		h.Activity.Append(g.ID, 0, u.ID, activity.MemberAdded, u.Name+" invited "+email+" to "+g.Name)
		render.RedirectInvite(w, r, back, email, token)
		return
	}

	// Name-only guest: reuse a guest with that name from this group, else create.
	guestID, err := h.findOrCreateGuest(g.ID, ident, u.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	h.Activity.Append(g.ID, 0, u.ID, activity.MemberAdded, ident+" was added to "+g.Name)
	msg := ident + " has been added to the group."
	if people, err := h.Store.KnownPeople(u.ID); err != nil {
		slog.Error("known people", "error", err)
	} else {
		for _, p := range people {
			if p.User.ID != guestID && strings.EqualFold(p.User.Name, ident) {
				msg = fmt.Sprintf("%s has been added as a new guest, separate from %s.", ident, p.Label)
				break
			}
		}
	}
	redirectFlash(w, r, back, msg, "ok")
}

// findOrCreateGuest adds a name-only member, avoiding duplicates per group and
// bringing back a guest who was removed.
func (h *Handlers) findOrCreateGuest(groupID int64, name string, invitedBy int64) (int64, error) {
	people, err := h.Expenses.People(groupID)
	if err != nil {
		return 0, err
	}
	for _, p := range people {
		if p.IsGuest && strings.EqualFold(p.Name, name) {
			return p.ID, h.Store.AddMember(groupID, p.ID)
		}
	}
	guest := user.User{Name: name, IsGuest: true,
		InvitedBy: sql.NullInt64{Int64: invitedBy, Valid: true}}
	if err := h.Users.Create(&guest); err != nil {
		return 0, err
	}
	return guest.ID, h.Store.AddMember(groupID, guest.ID)
}

// invitePath resolves the {id} and {invite} path values for a group member.
func (h *Handlers) invitePath(w http.ResponseWriter, r *http.Request) (groupID, inviteID int64, ok bool) {
	groupID, err1 := strconv.ParseInt(r.PathValue("id"), 10, 64)
	inviteID, err2 := strconv.ParseInt(r.PathValue("invite"), 10, 64)
	if err1 != nil || err2 != nil {
		h.notFound(w, r)
		return 0, 0, false
	}
	if member, _ := h.Store.IsMember(groupID, h.currentUser(r).ID); !member {
		h.notFound(w, r)
		return 0, 0, false
	}
	return groupID, inviteID, true
}

// RenewInvite serves POST /groups/{id}/invites/{invite}/renew: a fresh link
// for a pending invite, replacing the old one.
func (h *Handlers) RenewInvite(w http.ResponseWriter, r *http.Request) {
	groupID, inviteID, ok := h.invitePath(w, r)
	if !ok {
		return
	}
	email, token, err := h.Invites.Renew(inviteID, groupID)
	if errors.Is(err, auth.ErrNotFound) {
		redirectFlash(w, r, groupURL(groupID), "That invite has already been used or revoked.", "error")
		return
	}
	if err != nil {
		slog.Error("renew invite", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	render.RedirectInvite(w, r, groupURL(groupID), email, token)
}

// RevokeInvite serves POST /groups/{id}/invites/{invite}/revoke.
func (h *Handlers) RevokeInvite(w http.ResponseWriter, r *http.Request) {
	groupID, inviteID, ok := h.invitePath(w, r)
	if !ok {
		return
	}
	if err := h.Invites.Revoke(inviteID, groupID); err != nil {
		slog.Error("revoke invite", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	redirectFlash(w, r, groupURL(groupID), "Invite revoked. The link no longer works.", "ok")
}

// Settings serves POST /groups/{id}/settings.
func (h *Handlers) Settings(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.notFound(w, r)
		return
	}
	g, err := h.Store.ByID(id)
	if err != nil || g.Kind != KindGroup {
		h.notFound(w, r)
		return
	}
	if ok, _ := h.Store.IsMember(g.ID, u.ID); !ok {
		h.notFound(w, r)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		name = g.Name
	}
	if err := h.Store.Update(g.ID, name); err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	redirectFlash(w, r, groupURL(g.ID), "Group settings saved.", "ok")
}

// Settle serves POST /groups/{id}/settle: records a payment expense from one
// member to another.
func (h *Handlers) Settle(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.notFound(w, r)
		return
	}
	g, err := h.Store.ByID(id)
	if err != nil {
		h.notFound(w, r)
		return
	}
	if ok, _ := h.Store.IsMember(g.ID, u.ID); !ok {
		h.notFound(w, r)
		return
	}

	fromID, err1 := strconv.ParseInt(r.PostFormValue("from"), 10, 64)
	toID, err2 := strconv.ParseInt(r.PostFormValue("to"), 10, 64)
	amount, err3 := money.Parse(r.PostFormValue("amount"))
	if err1 != nil || err2 != nil || err3 != nil || amount <= 0 {
		redirectFlash(w, r, groupURL(g.ID), "Choose who paid, who received, and a positive amount.", "error")
		return
	}
	if fromID == toID {
		redirectFlash(w, r, groupURL(g.ID), "The payer and the recipient must be different people.", "error")
		return
	}
	people, err := h.Expenses.People(g.ID)
	if err != nil {
		slog.Error("group people", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	names := nameMap(people)
	if _, ok := names[fromID]; !ok {
		redirectFlash(w, r, groupURL(g.ID), "The payer must be a group member.", "error")
		return
	}
	if _, ok := names[toID]; !ok {
		redirectFlash(w, r, groupURL(g.ID), "The recipient must be a group member.", "error")
		return
	}

	date := strings.TrimSpace(r.PostFormValue("date"))
	if date == "" {
		date = time.Now().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", date); err != nil {
		redirectFlash(w, r, groupURL(g.ID), "The date must be in YYYY-MM-DD format.", "error")
		return
	}

	e := &expense.Expense{
		GroupID:     g.ID,
		Description: expense.PaymentDescription(names[fromID], names[toID]),
		Category:    "payment",
		Date:        date,
		Notes:       strings.TrimSpace(r.PostFormValue("notes")),
		IsPayment:   true,
		SplitMode:   expense.SplitEven,
		CreatedBy:   u.ID,
		Shares: []expense.Share{
			{UserID: fromID, Paid: amount},
			{UserID: toID, Owed: amount},
		},
	}
	if err := h.Expenses.Insert(e); err != nil {
		slog.Error("insert payment", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	h.Activity.Append(g.ID, e.ID, u.ID, activity.PaymentAdded,
		fmt.Sprintf("%s paid %s %s", names[fromID], names[toID], money.Format(amount, h.common(r, u).Symbol)))
	redirectFlash(w, r, groupURL(g.ID), "Payment recorded.", "ok")
}

func (h *Handlers) notFound(w http.ResponseWriter, r *http.Request) {
	h.Render.Render(w, http.StatusNotFound, "error.html", struct {
		render.Common
		Message string
	}{Common: h.Render.CommonFrom(r, nil), Message: "That page doesn't exist, or you don't have access to it."})
}

func groupURL(id int64) string { return fmt.Sprintf("/groups/%d", id) }

// redirectFlash is duplicated from auth to avoid an import direction problem.
func redirectFlash(w http.ResponseWriter, r *http.Request, path, flash, kind string) {
	http.Redirect(w, r, path+"?flash="+url.QueryEscape(flash)+"&flash-kind="+kind, http.StatusSeeOther)
}
