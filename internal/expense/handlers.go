package expense

// Page handlers for creating, editing, viewing and deleting expenses.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/money"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

type Handlers struct {
	Store    *Store
	Users    *user.Store
	Activity *activity.Store
	Render   *render.Renderer
}

// formPage is the template data for the new (draft), edit expense pages.
type formPage struct {
	render.Common
	GroupID      int64
	GroupName    string
	Members      []user.User
	Form         ExpenseForm
	Editing      bool
	ExpenseID    int64
	IsPayment    bool   // editing a settle-up payment: the form gets a hint
	Drafting     bool   // new-expense flow: the form autosaves to a draft
	DraftID      string // set when Drafting
	DraftStarted bool   // the draft holds something worth keeping
	Payload      string // JSON for the JS editor
	SubmitLabel  string
	Error        string
}

// formPayload is the JSON contract with web/static/js/expense-form.js. When
// JS is active it takes over the payer/participant/item sections and
// initialises them from this payload; without JS the server-rendered even
// mode fallback in the template still submits a valid form.
type formPayload struct {
	Members      []payloadMember   `json:"members"`
	Symbol       string            `json:"symbol"`
	Mode         string            `json:"mode"`
	Payments     []payloadPair     `json:"payments"`
	Participants []int64           `json:"participants"`
	Exact        map[string]string `json:"exact"`
	Percent      map[string]string `json:"percent"`
	Shares       map[string]string `json:"shares"`
	Items        []payloadItem     `json:"items"`
}

type payloadMember struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type payloadPair struct {
	UserID int64  `json:"id"`
	Amount string `json:"amount"`
}

type payloadItem struct {
	Description string   `json:"description"`
	Amount      string   `json:"amount"`
	People      []string `json:"people"` // user ids as strings, or "all"
}

func buildPayload(f ExpenseForm, members []user.User, symbol string) string {
	p := formPayload{
		Symbol:  symbol,
		Mode:    f.Mode,
		Exact:   map[string]string{},
		Percent: map[string]string{},
		Shares:  map[string]string{},
	}
	if p.Mode == "" {
		p.Mode = SplitEven
	}
	for _, m := range members {
		p.Members = append(p.Members, payloadMember{ID: m.ID, Name: m.Name})
	}
	for _, payer := range f.Payers {
		p.Payments = append(p.Payments, payloadPair{UserID: payer.UserID, Amount: payer.Amount})
	}
	for id, on := range f.Participants {
		if on {
			p.Participants = append(p.Participants, id)
		}
	}
	sortInt64s(p.Participants)
	for id, v := range f.Exact {
		p.Exact[strconv.FormatInt(id, 10)] = v
	}
	for id, v := range f.Percent {
		p.Percent[strconv.FormatInt(id, 10)] = v
	}
	for id, v := range f.Shares {
		p.Shares[strconv.FormatInt(id, 10)] = v
	}
	for _, it := range f.Items {
		p.Items = append(p.Items, payloadItem{Description: it.Description, Amount: it.Amount, People: it.People})
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// notFound renders a friendly 404 for group/expense access violations.
func notFound(w http.ResponseWriter, r *http.Request, rp *render.Renderer) {
	rp.Render(w, http.StatusNotFound, "error.html", errorPageData{
		Common:  rp.CommonFrom(r, nil),
		Message: "That page doesn't exist, or you don't have access to it.",
	})
}

type errorPageData struct {
	render.Common
	Message string
}

func (h *Handlers) currentUser(r *http.Request) *user.User { return auth.UserFrom(r) }

func (h *Handlers) common(r *http.Request, u *user.User) render.Common {
	return h.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest})
}

// memberOr404 checks the user can see the group and returns its members.
func (h *Handlers) memberOr404(w http.ResponseWriter, r *http.Request, groupID int64) ([]user.User, bool) {
	u := h.currentUser(r)
	ok, err := h.Store.IsMember(groupID, u.ID)
	if err != nil {
		slog.Error("membership check", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return nil, false
	}
	if !ok {
		notFound(w, r, h.Render)
		return nil, false
	}
	members, err := h.Store.MemberList(groupID)
	if err != nil {
		slog.Error("member list", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return nil, false
	}
	return members, true
}

// buildExpense validates the form and assembles a share-complete Expense.
func (h *Handlers) buildExpense(form *ExpenseForm, memberIDs []int64, groupID, createdBy int64) (*Expense, string) {
	in, msg := form.ToSplitInput(memberIDs)
	if msg != "" {
		return nil, msg
	}
	owed, err := in.ComputeOwed()
	if err != nil {
		return nil, err.Error()
	}
	e := &Expense{
		GroupID:     groupID,
		Description: form.Description,
		Notes:       form.Notes,
		Category:    form.Category,
		Date:        form.Date,
		SplitMode:   form.Mode,
		ReceiptFile: form.ReceiptFile,
		CreatedBy:   createdBy,
	}
	if !ValidReceiptFile(e.ReceiptFile) {
		e.ReceiptFile = ""
	}

	// One share row per participant carrying both sides: a payer who is
	// also an ower must keep their owed amount (Σ paid == Σ owed).
	shares := map[int64]*Share{}
	shareFor := func(uid int64) *Share {
		sh, ok := shares[uid]
		if !ok {
			sh = &Share{UserID: uid}
			shares[uid] = sh
		}
		return sh
	}
	for _, p := range in.Payers {
		shareFor(p.UserID).Paid = p.Amount
	}
	for uid := range owed {
		shareFor(uid).Owed = owed[uid]
	}
	// Weights cover people whose share rounded to zero, so that editing shows
	// the split as it was entered.
	switch form.Mode {
	case SplitEven:
		for _, uid := range in.Participants {
			shareFor(uid).Weight = 1
		}
	case SplitPercent:
		for uid, bp := range in.Percent {
			if bp != 0 {
				shareFor(uid).Weight = bp
			}
		}
	case SplitShares:
		for uid, n := range in.SharesWeight {
			if n != 0 {
				shareFor(uid).Weight = n
			}
		}
	}
	ids := make([]int64, 0, len(shares))
	for uid := range shares {
		ids = append(ids, uid)
	}
	sortInt64s(ids)
	for _, uid := range ids {
		e.Shares = append(e.Shares, *shares[uid])
	}

	for _, it := range form.Items {
		assignees, err := it.assignees(memberIDs)
		if err != nil {
			return nil, err.Error()
		}
		e.Items = append(e.Items, Item{Description: it.Description, Amount: it.amountValue(), Assignees: assignees})
	}
	return e, ""
}

// Edit serves GET/POST /expenses/{id}/edit.
func (h *Handlers) Edit(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		notFound(w, r, h.Render)
		return
	}
	e, err := h.Store.ByID(id)
	if errors.Is(err, ErrNotFound) {
		notFound(w, r, h.Render)
		return
	}
	if err != nil {
		slog.Error("load expense", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	members, ok := h.memberOr404(w, r, e.GroupID)
	if !ok {
		return
	}
	people, err := h.Store.People(e.GroupID)
	if err != nil {
		slog.Error("group people", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	members = withFormerMembers(members, people, e)
	groupName, _ := h.Store.GroupName(e.GroupID, u.ID)
	memberIDs := memberIDList(members)

	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		form := ParseExpenseForm(r.PostForm, memberIDs)
		simplePayment := e.IsPayment && r.PostForm.Has("from")
		if simplePayment {
			form = paymentForm(r.PostForm, e, members)
		}
		updated, errMsg := h.buildExpense(&form, memberIDs, e.GroupID, e.CreatedBy)
		if simplePayment && r.PostForm.Get("from") == r.PostForm.Get("to") {
			errMsg = "The payer and the recipient must be different people."
		}
		if errMsg == "" && e.IsPayment && !updated.IsValidPaymentShape() {
			// A save that would recompute the payment as a split (e.g. the
			// no-JS fallback, or switching tabs) would silently rewrite the
			// ledger; keep payments payments.
			errMsg = "A settle-up payment records one person paying another: keep a single payer and one exact amount for the recipient."
		}
		if errMsg == "" {
			updated.ID = e.ID
			updated.IsPayment = e.IsPayment
			if err := h.Store.Update(updated); err != nil {
				slog.Error("update expense", "error", err)
				http.Error(w, "database error", http.StatusInternalServerError)
				return
			}
			names := map[int64]string{}
			for _, m := range members {
				names[m.ID] = m.Name
			}
			detail := changeSummary(e, *updated, names, h.common(r, u).Symbol)
			if detail == "" {
				detail = "no changes"
			}
			h.Activity.Append(e.GroupID, e.ID, u.ID, activity.ExpenseUpdated,
				fmt.Sprintf("%s updated “%s” (%s)", u.Name, updated.Description, detail))
			http.Redirect(w, r, fmt.Sprintf("/expenses/%d", e.ID), http.StatusSeeOther)
			return
		}
		if simplePayment {
			h.renderPaymentForm(w, r, http.StatusUnprocessableEntity, paymentPage{
				GroupName: groupName, Members: members, ExpenseID: e.ID, Error: errMsg,
				FromID: parseID(r.PostForm.Get("from")), ToID: parseID(r.PostForm.Get("to")),
				Amount: r.PostForm.Get("amount"), Date: form.Date, Notes: form.Notes,
			})
			return
		}
		page := formPage{
			Common: h.common(r, u), GroupID: e.GroupID, GroupName: groupName,
			Members: members, Form: form, Editing: true, ExpenseID: e.ID,
			IsPayment: e.IsPayment, Error: errMsg, SubmitLabel: "Save changes",
		}
		page.Payload = buildPayload(page.Form, members, page.Symbol)
		h.Render.Render(w, http.StatusUnprocessableEntity, "expense-form.html", page)
		return
	}

	if e.IsPayment && e.IsValidPaymentShape() {
		from, to := paymentParties(e)
		h.renderPaymentForm(w, r, http.StatusOK, paymentPage{
			GroupName: groupName, Members: members, ExpenseID: e.ID,
			FromID: from, ToID: to,
			Amount: formatAmount(e.Total()), Date: e.Date, Notes: e.Notes,
		})
		return
	}

	form := formFromExpense(e, memberIDs)
	page := formPage{
		Common: h.common(r, u), GroupID: e.GroupID, GroupName: groupName,
		Members: members, Form: form, Editing: true, ExpenseID: e.ID,
		IsPayment: e.IsPayment, SubmitLabel: "Save changes",
	}
	page.Payload = buildPayload(page.Form, members, page.Symbol)
	h.Render.Render(w, http.StatusOK, "expense-form.html", page)
}

// withFormerMembers adds people who have left the group but are part of the
// expense, so that editing it doesn't drop their share.
func withFormerMembers(members, people []user.User, e Expense) []user.User {
	keep := map[int64]bool{}
	for _, m := range members {
		keep[m.ID] = true
	}
	for _, s := range e.Shares {
		keep[s.UserID] = true
	}
	for _, it := range e.Items {
		for _, id := range it.Assignees {
			keep[id] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(people), func(p user.User) bool { return !keep[p.ID] })
}

// paymentPage is the data for editing a settle-up payment.
type paymentPage struct {
	render.Common
	GroupName string
	Members   []user.User
	ExpenseID int64
	FromID    int64
	ToID      int64
	Amount    string
	Date      string
	Notes     string
	Error     string
}

func (h *Handlers) renderPaymentForm(w http.ResponseWriter, r *http.Request, status int, page paymentPage) {
	page.Common = h.common(r, h.currentUser(r))
	h.Render.Render(w, status, "payment-form.html", page)
}

func paymentParties(e Expense) (from, to int64) {
	for _, s := range e.Shares {
		if s.Paid > 0 {
			from = s.UserID
		}
		if s.Owed > 0 {
			to = s.UserID
		}
	}
	return from, to
}

// paymentForm maps the from/to/amount fields of the payment form onto an
// exact split, which is how payments are stored.
func paymentForm(values url.Values, old Expense, members []user.User) ExpenseForm {
	from, to := parseID(values.Get("from")), parseID(values.Get("to"))
	amount := strings.TrimSpace(values.Get("amount"))
	f := ExpenseForm{
		Description: old.Description,
		Notes:       strings.TrimSpace(values.Get("notes")),
		Category:    "payment",
		Date:        strings.TrimSpace(values.Get("date")),
		Mode:        SplitExact,
		ReceiptFile: old.ReceiptFile,
		Payers:      []FormPayer{{UserID: from, Amount: amount}},
		Exact:       map[int64]string{to: amount},
	}
	if oldFrom, oldTo := paymentParties(old); from != oldFrom || to != oldTo {
		names := map[int64]string{}
		for _, m := range members {
			names[m.ID] = m.Name
		}
		f.Description = PaymentDescription(names[from], names[to])
	}
	return f
}

// parseID returns 0, which is never a valid id, for anything unparseable.
func parseID(s string) int64 {
	id, _ := strconv.ParseInt(s, 10, 64)
	return id
}

// formFromExpense reconstructs an editable form from a stored expense, using
// the share weights to show the split as it was entered. Percent and shares
// expenses saved before weights were stored are presented in exact mode: the
// owed amounts are all that is known about them, and saving the untouched
// form reproduces the same share rows.
func formFromExpense(e Expense, memberIDs []int64) ExpenseForm {
	f := ExpenseForm{
		Description:  e.Description,
		Notes:        e.Notes,
		Category:     e.Category,
		Date:         e.Date,
		Mode:         e.SplitMode,
		ReceiptFile:  e.ReceiptFile,
		Participants: map[int64]bool{},
		Exact:        map[int64]string{},
		Percent:      map[int64]string{},
		Shares:       map[int64]string{},
	}
	weighted := slices.ContainsFunc(e.Shares, func(s Share) bool { return s.Weight > 0 })
	switch {
	case e.IsPayment:
		f.Mode = SplitExact
	case e.SplitMode == SplitEven || e.SplitMode == SplitItemized:
	case (e.SplitMode == SplitPercent || e.SplitMode == SplitShares) && weighted:
	default:
		f.Mode = SplitExact
	}
	for _, s := range e.Shares {
		if s.Paid > 0 {
			f.Payers = append(f.Payers, FormPayer{UserID: s.UserID, Amount: formatAmount(s.Paid)})
		}
		switch f.Mode {
		case SplitEven:
			// Without weights, a payer outside the split can't be told apart
			// from a participant.
			if s.Weight > 0 || !weighted {
				f.Participants[s.UserID] = true
			}
		case SplitPercent:
			if s.Weight > 0 {
				f.Percent[s.UserID] = strings.TrimSuffix(basisPoints(s.Weight), ".00")
			}
		case SplitShares:
			if s.Weight > 0 {
				f.Shares[s.UserID] = strconv.FormatInt(s.Weight, 10)
			}
		default:
			if s.Owed > 0 {
				f.Exact[s.UserID] = formatAmount(s.Owed)
			}
		}
	}
	for _, it := range e.Items {
		fi := FormItem{Description: it.Description, Amount: formatAmount(it.Amount)}
		if len(memberIDs) > 0 && len(it.Assignees) == len(memberIDs) {
			fi.People = []string{"all"}
		} else {
			for _, a := range it.Assignees {
				fi.People = append(fi.People, strconv.FormatInt(a, 10))
			}
		}
		f.Items = append(f.Items, fi)
	}
	return f
}

func formatAmount(v int64) string {
	if v == 0 {
		return ""
	}
	return money.Format(v, "")
}

// changeSummary describes what an edit changed, for the activity feed
// entry: renamed/description, date, category, notes, amount, payer and
// recipient/split. Empty when nothing observable changed.
func changeSummary(oldE, newE Expense, names map[int64]string, symbol string) string {
	var parts []string
	if oldE.Description != newE.Description {
		parts = append(parts, fmt.Sprintf("renamed from “%s”", oldE.Description))
	}
	if oldE.Date != newE.Date {
		parts = append(parts, "date → "+newE.Date)
	}
	if oldE.Category != newE.Category {
		parts = append(parts, "category → "+newE.Category)
	}
	if oldE.Notes != newE.Notes {
		parts = append(parts, "notes changed")
	}
	if oldE.Total() != newE.Total() {
		parts = append(parts, fmt.Sprintf("amount %s → %s",
			money.Format(oldE.Total(), symbol), money.Format(newE.Total(), symbol)))
	}
	if diff := userSideDiff(paidBy(oldE.Shares), paidBy(newE.Shares), names); diff != "" {
		parts = append(parts, "payer "+diff)
	}
	if newE.IsPayment {
		if diff := userSideDiff(owedBy(oldE.Shares), owedBy(newE.Shares), names); diff != "" {
			parts = append(parts, "recipient "+diff)
		}
	} else if oldE.Total() == newE.Total() && !maps.Equal(owedBy(oldE.Shares), owedBy(newE.Shares)) {
		// Same people, different shares of an unchanged total.
		parts = append(parts, "split changed")
	}
	return strings.Join(parts, ", ")
}

// userSideDiff describes a change in who holds one side of the shares:
// "A → B" for a single-person swap, "changed" for any other reshuffle, ""
// when the same users are involved.
func userSideDiff(oldM, newM map[int64]int64, names map[int64]string) string {
	if slices.Equal(userIDs(oldM), userIDs(newM)) {
		return ""
	}
	if len(oldM) == 1 && len(newM) == 1 {
		var from, to int64
		for id := range oldM {
			from = id
		}
		for id := range newM {
			to = id
		}
		return names[from] + " → " + names[to]
	}
	return "changed"
}

// paidBy / owedBy collapse share rows into per-user side totals.
func paidBy(shares []Share) map[int64]int64 {
	m := map[int64]int64{}
	for _, s := range shares {
		if s.Paid != 0 {
			m[s.UserID] += s.Paid
		}
	}
	return m
}

func owedBy(shares []Share) map[int64]int64 {
	m := map[int64]int64{}
	for _, s := range shares {
		if s.Owed != 0 {
			m[s.UserID] += s.Owed
		}
	}
	return m
}

func userIDs(m map[int64]int64) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sortInt64s(out)
	return out
}

// Detail serves GET /expenses/{id}.
func (h *Handlers) Detail(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		notFound(w, r, h.Render)
		return
	}
	e, err := h.Store.ByID(id)
	if errors.Is(err, ErrNotFound) {
		notFound(w, r, h.Render)
		return
	}
	if err != nil {
		slog.Error("load expense", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	members, ok := h.memberOr404(w, r, e.GroupID)
	if !ok {
		return
	}
	people, err := h.Store.People(e.GroupID)
	if err != nil {
		slog.Error("group people", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	names := map[int64]string{}
	for _, m := range people {
		names[m.ID] = m.Name
	}
	groupName, _ := h.Store.GroupName(e.GroupID, u.ID)

	names[u.ID] = "you"

	page := detailPage{
		Common: h.common(r, u), Expense: e, GroupName: groupName,
		Title: e.Description, ReceiptURL: receiptURL(e.ReceiptFile),
	}
	if e.IsPayment {
		page.Title = e.PaymentTitle(names, u.ID)
	}
	for _, s := range e.Shares {
		row := detailShare{Name: names[s.UserID], Paid: s.Paid, Owed: s.Owed}
		if s.UserID == u.ID {
			page.Impact = s.Paid - s.Owed
			page.Shares = slices.Insert(page.Shares, 0, row)
		} else {
			page.Shares = append(page.Shares, row)
		}
	}
	for _, it := range e.Items {
		page.Items = append(page.Items, detailItem{
			Description: it.Description, Amount: it.Amount, People: assigneeNames(it.Assignees, members, names),
		})
	}
	if page.History, err = h.Activity.ForExpense(e.ID); err != nil {
		slog.Error("expense history", "error", err)
	}
	h.Render.Render(w, http.StatusOK, "expense-detail.html", page)
}

// detailPage shows an expense as a receipt from the viewer's side.
type detailPage struct {
	render.Common
	Expense    Expense
	Title      string
	GroupName  string
	Shares     []detailShare // the viewer's first
	Items      []detailItem
	Impact     int64 // what it did to the viewer's balance
	ReceiptURL string
	History    []activity.Entry
}

type detailShare struct {
	Name string
	Paid int64
	Owed int64
}

type detailItem struct {
	Description string
	Amount      int64
	People      string
}

func assigneeNames(ids []int64, members []user.User, names map[int64]string) string {
	everyone := len(members) > 2 && !slices.ContainsFunc(members, func(m user.User) bool { return !slices.Contains(ids, m.ID) })
	if everyone && len(ids) == len(members) {
		return "everyone"
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = names[id]
	}
	return strings.Join(out, ", ")
}

func receiptURL(file string) string {
	if file == "" {
		return ""
	}
	return "/receipts/" + file
}

// Delete serves POST /expenses/{id}/delete.
func (h *Handlers) Delete(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		notFound(w, r, h.Render)
		return
	}
	e, err := h.Store.ByID(id)
	if errors.Is(err, ErrNotFound) {
		notFound(w, r, h.Render)
		return
	}
	if err != nil {
		slog.Error("load expense", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if _, ok := h.memberOr404(w, r, e.GroupID); !ok {
		return
	}
	if err := h.Store.SoftDelete(e.ID); err != nil {
		slog.Error("delete expense", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	h.Activity.Append(e.GroupID, e.ID, u.ID, activity.ExpenseDeleted,
		fmt.Sprintf("%s deleted “%s”", u.Name, e.Description))
	render.RedirectDeleted(w, r, fmt.Sprintf("/groups/%d", e.GroupID), fmt.Sprintf("“%s” deleted.", e.Description), e.ID)
}

// Restore serves POST /expenses/{id}/restore: undo a delete.
func (h *Handlers) Restore(w http.ResponseWriter, r *http.Request) {
	u := h.currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		notFound(w, r, h.Render)
		return
	}
	groupID, description, err := h.Store.Deleted(id)
	if errors.Is(err, ErrNotFound) {
		notFound(w, r, h.Render)
		return
	}
	if err != nil {
		slog.Error("load deleted expense", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if _, ok := h.memberOr404(w, r, groupID); !ok {
		return
	}
	if err := h.Store.Restore(id); err != nil {
		slog.Error("restore expense", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	h.Activity.Append(groupID, id, u.ID, activity.ExpenseRestored,
		fmt.Sprintf("%s restored “%s”", u.Name, description))
	render.RedirectFlash(w, r, fmt.Sprintf("/groups/%d", groupID), fmt.Sprintf("“%s” restored.", description))
}

func memberIDList(members []user.User) []int64 {
	out := make([]int64, len(members))
	for i, m := range members {
		out[i] = m.ID
	}
	return out
}
