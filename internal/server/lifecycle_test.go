package server

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// flash posts a form and returns where it redirected and the message shown.
func (a *app) flash(t *testing.T, path, body string) (dest, msg string) {
	t.Helper()
	loc, err := a.postOK(t, path, body).Location()
	if err != nil {
		t.Fatal(err)
	}
	return loc.Path, loc.Query().Get("flash")
}

func (a *app) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := a.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (a *app) nets(t *testing.T, groupID int64) map[int64]int64 {
	t.Helper()
	rows, err := a.db.Query(`
		SELECT es.user_id, SUM(es.paid - es.owed) FROM expense_shares es JOIN expenses e ON e.id = es.expense_id
		WHERE e.group_id = ? AND e.deleted_at IS NULL GROUP BY es.user_id`, groupID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, net int64
		if err := rows.Scan(&id, &net); err != nil {
			t.Fatal(err)
		}
		if net != 0 {
			out[id] = net
		}
	}
	return out
}

// createAccount is createUser with an email, so the user can be looked up by it.
func (a *app) createAccount(t *testing.T, name, email string) int64 {
	t.Helper()
	id := a.createUser(t, name)
	if _, err := a.db.Exec(`UPDATE users SET email = ? WHERE id = ?`, email, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (a *app) join(t *testing.T, groupID, userID int64) {
	t.Helper()
	if _, err := a.db.Exec(`INSERT INTO memberships (group_id, user_id) VALUES (?, ?)`, groupID, userID); err != nil {
		t.Fatal(err)
	}
}

func (a *app) addExpense(t *testing.T, groupID int64, fields string) {
	t.Helper()
	a.postOK(t, a.openDraft(t, groupID)+"/submit", "description=Dinner&date=2026-12-01&"+fields)
}

// flatWithBob is Alice (1) and the account Bob (2) in group 1.
func flatWithBob(t *testing.T) *app {
	t.Helper()
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	a.createAccount(t, "Bob", "bob@example.com")
	a.postOK(t, "/groups", "name=Flat")
	a.postOK(t, "/groups/1/members", "identity=bob@example.com")
	return a
}

func TestLeaveGroup(t *testing.T) {
	a := flatWithBob(t)
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on&participant_2=on")

	a.loginAs(t, 2)
	if dest, msg := a.flash(t, "/groups/1/leave", ""); dest != "/groups/1/settings" || !strings.Contains(msg, "Settle") {
		t.Fatalf("leaving with a balance: %s %q", dest, msg)
	}
	a.postOK(t, "/groups/1/settle", "from=2&to=1&amount=5")
	a.openDraft(t, 1)
	if dest, _ := a.flash(t, "/groups/1/leave", ""); dest != "/groups" {
		t.Fatalf("leave went to %s", dest)
	}
	if code, _ := a.get(t, "/groups/1"); code != http.StatusNotFound {
		t.Errorf("group after leaving: %d, want 404", code)
	}
	if n := a.count(t, `SELECT COUNT(*) FROM expense_drafts WHERE user_id = 2`); n != 0 {
		t.Error("the leaver's draft was kept")
	}

	// Bob keeps his name and, when the expense is edited, his share.
	a.loginAs(t, 1)
	if _, body := a.get(t, "/expenses/1"); !strings.Contains(body, "Bob") {
		t.Error("expense page lost the name of someone who left")
	}
	if _, body := a.get(t, "/expenses/1/edit"); !strings.Contains(body, "Bob") {
		t.Error("edit form lost someone who left")
	}
	a.postOK(t, "/expenses/1/edit", "description=Dinner&date=2026-12-01&split_mode=even&payer_id_0=1&payer_amount_0=12&participant_1=on&participant_2=on")
	if got, want := a.nets(t, 1), map[int64]int64{1: 100, 2: -100}; !maps.Equal(got, want) {
		t.Fatalf("balances after edit %v, want %v", got, want)
	}
	if _, body := a.get(t, "/groups/1"); !strings.Contains(body, `<span class="tag">left</span>`) {
		t.Error("group page hides the balance of someone who left")
	}
	a.postOK(t, "/groups/1/settle", "from=2&to=1&amount=1")
	if got := a.nets(t, 1); len(got) != 0 {
		t.Errorf("settling with someone who left: %v", got)
	}

	// New expenses don't offer them.
	if _, body := a.get(t, a.openDraft(t, 1)); strings.Contains(body, "Bob") {
		t.Error("new expense offers someone who left")
	}

	if _, msg := a.flash(t, "/groups/1/leave", ""); !strings.Contains(msg, "Delete it instead") {
		t.Errorf("last account leaving: %q", msg)
	}
}

func TestRemoveMember(t *testing.T) {
	a := flatWithBob(t)
	a.postOK(t, "/groups/1/members", "identity=Dave") // guest 3
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on&participant_3=on")

	if _, msg := a.flash(t, "/groups/1/members/3/remove", ""); !strings.Contains(msg, "balance") {
		t.Errorf("removing someone who owes: %q", msg)
	}
	a.postOK(t, "/groups/1/members/2/remove", "")
	if got := a.count(t, `SELECT COUNT(*) FROM memberships WHERE group_id = 1`); got != 2 {
		t.Errorf("%d members left, want 2", got)
	}
	a.postOK(t, "/groups/1/settle", "from=3&to=1&amount=5")
	a.postOK(t, "/groups/1/members/3/remove", "")
	a.postOK(t, "/groups/1/members", "identity=dave")
	if n := a.count(t, `SELECT COUNT(*) FROM memberships WHERE group_id = 1 AND user_id = 3`); n != 1 {
		t.Error("re-adding a removed guest didn't bring back the same one")
	}
	for _, id := range []int{1, 2, 99} { // yourself, already removed, unknown
		if resp := a.post(t, fmt.Sprintf("/groups/1/members/%d/remove", id), ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("remove %d: %d, want 404", id, resp.StatusCode)
		}
	}
	a.loginAs(t, 2)
	for _, path := range []string{"/groups/1/members/3/remove", "/groups/1/archive", "/groups/1/leave", "/groups/1/delete"} {
		if resp := a.post(t, path, "confirm=Flat"); resp.StatusCode != http.StatusNotFound {
			t.Errorf("non-member POST %s: %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestArchiveGroup(t *testing.T) {
	a := flatWithBob(t)
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on&participant_2=on")
	draft := a.openDraft(t, 1)
	fields := "description=Late&date=2026-12-01&split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on"
	a.put(t, draft, fields)

	a.postOK(t, "/groups/1/archive", "")
	_, body := a.get(t, "/")
	if strings.Contains(body, `href="/groups/1/expenses/new"`) || strings.Contains(body, draft) {
		t.Error("dashboard offers new expenses in an archived group")
	}
	if !strings.Contains(body, "£5.00") {
		t.Error("archived balances should still count")
	}
	if _, body := a.get(t, "/groups"); !strings.Contains(body, "Archived") || !strings.Contains(body, "Flat") {
		t.Error("archived group missing from the groups page")
	}
	if loc, _ := a.get2(t, "/groups/1/expenses/new").Location(); loc == nil || loc.Path != "/groups/1" {
		t.Errorf("new expense went to %v", loc)
	}
	if resp := a.post(t, draft+"/submit", fields); resp.StatusCode == http.StatusSeeOther {
		t.Error("draft was saved into an archived group")
	}
	a.postOK(t, "/groups/1/settle", "from=2&to=1&amount=5")
	if got := a.nets(t, 1); len(got) != 0 {
		t.Errorf("settling an archived group: %v", got)
	}
	a.postOK(t, "/groups/1/unarchive", "")
	a.postOK(t, draft+"/submit", fields)
}

func TestDeleteGroup(t *testing.T) {
	a := flatWithBob(t)
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on&participant_2=on")
	token := inviteToken(t, a.postOK(t, "/groups/1/members", "identity=new@example.com"))

	a.loginAs(t, 2)
	if _, msg := a.flash(t, "/groups/1/delete", "confirm=Flat"); !strings.Contains(msg, "Only the person") {
		t.Errorf("delete by another member: %q", msg)
	}
	a.loginAs(t, 1)
	if _, msg := a.flash(t, "/groups/1/delete", "confirm=Flatt"); !strings.Contains(msg, "didn't match") {
		t.Errorf("wrong confirmation: %q", msg)
	}
	if dest, _ := a.flash(t, "/groups/1/delete", "confirm=flat"); dest != "/groups" {
		t.Errorf("delete went to %s", dest)
	}
	for _, path := range []string{"/groups/1", "/groups/1/settings", "/groups/1/export.csv", "/groups/1/expenses/new", "/expenses/1", "/expenses/1/edit"} {
		if code, _ := a.get(t, path); code != http.StatusNotFound {
			t.Errorf("%s after delete: %d, want 404", path, code)
		}
	}
	for _, path := range []string{"/", "/groups", "/activity"} {
		if _, body := a.get(t, path); strings.Contains(body, "/groups/1") || strings.Contains(body, "£5.00") {
			t.Errorf("%s still shows the deleted group", path)
		}
	}
	if _, body := a.get(t, "/invite/"+token); strings.Contains(body, "Flat") {
		t.Error("invite to a deleted group still works")
	}
}

func TestLinkGuestToAccount(t *testing.T) {
	a := flatWithBob(t)
	a.postOK(t, "/groups/1/members", "identity=Dave") // guest 3
	const all = "&participant_1=on&participant_2=on&participant_3=on"
	a.addExpense(t, 1, "split_mode=even&payer_id_0=3&payer_amount_0=30"+all)                                                                                 // 1
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=30"+all)                                                                                 // 2
	a.addExpense(t, 1, "split_mode=itemized&payer_id_0=1&payer_amount_0=9&item_desc_0=Cake&item_amount_0=9&item_people_0=1&item_people_0=2&item_people_0=3") // 3
	a.postOK(t, "/groups/1/settle", "from=2&to=3&amount=4")                                                                                                  // 4
	before := a.nets(t, 1)

	a.postOK(t, "/groups", "name=Trip")
	a.join(t, 2, 3) // without Bob

	dest, msg := a.flash(t, "/guests/3/link", "group=1&email=BOB@example.com")
	if dest != "/groups/1/settings" || !strings.Contains(msg, "Bob's account") {
		t.Fatalf("link: %s %q", dest, msg)
	}
	want := map[int64]int64{1: before[1], 2: before[2] + before[3]}
	if got := a.nets(t, 1); !maps.Equal(got, want) {
		t.Errorf("balances %v, want %v", got, want)
	}
	if n := a.count(t, `SELECT COUNT(*) FROM users WHERE id = 3`) + a.count(t, `SELECT COUNT(*) FROM expense_shares WHERE user_id = 3`); n != 0 {
		t.Error("guest still exists")
	}
	if n := a.count(t, `SELECT COUNT(*) FROM memberships WHERE group_id = 2 AND user_id = 2`); n != 1 {
		t.Error("account didn't join the guest's other group")
	}
	if n := a.count(t, `SELECT COUNT(*) FROM expenses WHERE id = 4 AND deleted_at IS NULL`); n != 0 {
		t.Error("payment between the two became a payment to oneself")
	}

	// Saving the merged expenses unchanged must not move any money.
	a.postOK(t, "/expenses/1/edit", "description=Dinner&date=2026-12-01&split_mode=shares&payer_id_0=2&payer_amount_0=30&shares_1=1&shares_2=2")
	for id, mode := range map[int]string{1: "shares", 2: "shares", 3: "exact"} {
		if n := a.count(t, `SELECT COUNT(*) FROM expenses WHERE id = ? AND split_mode = ?`, id, mode); n != 1 {
			t.Errorf("expense %d is not split by %s", id, mode)
		}
		if code, _ := a.get(t, fmt.Sprintf("/expenses/%d/edit", id)); code != 200 {
			t.Errorf("edit expense %d: %d", id, code)
		}
	}
	if got := a.nets(t, 1); !maps.Equal(got, want) {
		t.Errorf("balances after re-saving %v, want %v", got, want)
	}
	if _, body := a.get(t, "/groups/1"); !strings.Contains(body, "linked the guest Dave to Bob") {
		t.Error("link missing from the group's activity")
	}
}

func TestLinkGuestByInvite(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	a.postOK(t, "/friends", "identity=Dave") // guest 2, ledger 1
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on&participant_2=on")

	first := inviteToken(t, a.postOK(t, "/guests/2/link", "email=wrong@example.com"))
	resp := a.postOK(t, "/guests/2/link", "email=dave@example.com")
	if loc, _ := resp.Location(); loc.Path != "/friends/2" {
		t.Errorf("link went to %s", loc.Path)
	}
	if _, body := a.get(t, "/invite/"+first); strings.Contains(body, "wrong@example.com") {
		t.Error("the replaced email's invite still works")
	}
	a.postOK(t, "/invite/"+inviteToken(t, resp), "name=Dave&password=davepass1")
	if n := a.count(t, `SELECT COUNT(*) FROM users WHERE id = 2 AND NOT is_guest AND email = 'dave@example.com'`); n != 1 {
		t.Error("claiming the invite didn't take over the guest")
	}
	if _, body := a.get(t, "/friends/1"); !strings.Contains(body, "£5.00") {
		t.Error("Dave can't see the balance he took over")
	}
}

// Two guests for one person: the direct ledgers with Alice become one.
func TestLinkGuestMergesDirectLedgers(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	a.createAccount(t, "Bob", "bob@example.com")
	a.postOK(t, "/friends", "identity=bob@example.com") // ledger 1
	a.postOK(t, "/friends", "identity=Bobby")           // guest 3, ledger 2
	a.addExpense(t, 1, "split_mode=even&payer_id_0=1&payer_amount_0=10&participant_1=on&participant_2=on")
	a.addExpense(t, 2, "split_mode=even&payer_id_0=1&payer_amount_0=20&participant_1=on&participant_3=on")

	if dest, msg := a.flash(t, "/guests/3/link", "email=alice@example.com"); dest != "/friends/3" || !strings.Contains(msg, "can't be the same person") {
		t.Errorf("linking a guest to yourself: %s %q", dest, msg)
	}
	if dest, _ := a.flash(t, "/guests/3/link", "email=bob@example.com"); dest != "/friends/2" {
		t.Errorf("link went to %s", dest)
	}
	if got, want := a.nets(t, 1), map[int64]int64{1: 1500, 2: -1500}; !maps.Equal(got, want) {
		t.Errorf("balances %v, want %v", got, want)
	}
	if n := a.count(t, `SELECT COUNT(*) FROM groups`); n != 1 {
		t.Errorf("%d ledgers left, want 1", n)
	}
}

func TestLinkGuestPermissions(t *testing.T) {
	a := flatWithBob(t)
	a.createAccount(t, "Mallory", "mallory@example.com") // 3
	a.postOK(t, "/groups/1/members", "identity=Dave")    // guest 4
	a.postOK(t, "/groups", "name=Private")
	a.join(t, 2, 4)

	link := "email=" + url.QueryEscape("mallory@example.com")
	if resp := a.post(t, "/guests/2/link", link); resp.StatusCode != http.StatusNotFound {
		t.Errorf("linking a real account: %d, want 404", resp.StatusCode)
	}
	a.loginAs(t, 3)
	if resp := a.post(t, "/guests/4/link", link); resp.StatusCode != http.StatusNotFound {
		t.Errorf("linking a stranger's guest: %d, want 404", resp.StatusCode)
	}
	// Bob shares Flat with the guest, but must not gain access to Private.
	a.loginAs(t, 2)
	if _, msg := a.flash(t, "/guests/4/link", "group=1&"+link); !strings.Contains(msg, "not part of") {
		t.Errorf("linking a guest used elsewhere: %q", msg)
	}
	if n := a.count(t, `SELECT COUNT(*) FROM users WHERE id = 4`); n != 1 {
		t.Error("guest was merged")
	}
}

func TestDeleteExpenseCanBeUndone(t *testing.T) {
	a := flatWithBob(t)
	a.addExpense(t, 1, "payer_id_0=1&payer_amount_0=10.00&participant_2=on")
	before := a.nets(t, 1)

	loc, _ := a.postOK(t, "/expenses/1/delete", "").Location()
	if loc.Path != "/groups/1" || loc.Query().Get("undo") != "1" {
		t.Fatalf("delete redirected to %s", loc)
	}
	if _, body := a.get(t, loc.RequestURI()); !strings.Contains(body, `action="/expenses/1/restore"`) {
		t.Error("no undo offered after deleting")
	}

	me := a.createAccount(t, "Eve", "eve@example.com")
	a.loginAs(t, me)
	if resp := a.post(t, "/expenses/1/restore", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("restore by a stranger: %d, want 404", resp.StatusCode)
	}

	a.loginAs(t, 1)
	a.postOK(t, "/expenses/1/restore", "")
	if after := a.nets(t, 1); !maps.Equal(before, after) {
		t.Errorf("balances after undo: %v, want %v", after, before)
	}
	if resp := a.post(t, "/expenses/1/restore", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("restoring a live expense: %d, want 404", resp.StatusCode)
	}
}

func TestAddKnownPersonToAnotherGroup(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	a.postOK(t, "/groups", "name=Flat")
	a.postOK(t, "/groups", "name=Trip")
	a.postOK(t, "/groups/1/members", "identity=Bob")

	if _, body := a.get(t, "/groups/2"); !strings.Contains(body, `<option value="Bob (Flat)">`) {
		t.Error("Bob is not suggested for the second group")
	}
	a.postOK(t, "/groups/2/members", "identity=Bob+(Flat)")
	a.postOK(t, "/friends", "identity=Bob+(Flat)")
	if n := a.count(t, `SELECT COUNT(*) FROM users`); n != 2 {
		t.Errorf("%d users, want only Alice and Bob", n)
	}
	if n := a.count(t, `SELECT COUNT(*) FROM memberships WHERE user_id = 2`); n != 3 {
		t.Errorf("Bob is in %d ledgers, want 3", n)
	}

	a.postOK(t, "/groups", "name=Work")
	if _, msg := a.flash(t, "/groups/4/members", "identity=bob"); !strings.Contains(msg, "separate from Bob (Flat)") {
		t.Errorf("adding a namesake said %q", msg)
	}

	// Labels only name people the user shares something with.
	a.loginAs(t, a.createAccount(t, "Eve", "eve@example.com"))
	a.postOK(t, "/friends", "identity=Bob+(Flat)")
	if n := a.count(t, `SELECT COUNT(*) FROM memberships WHERE user_id = 2`); n != 3 {
		t.Error("a stranger befriended Bob by label")
	}
}

func TestRedirectsAreNotCached(t *testing.T) {
	a := flatWithBob(t)
	for _, path := range []string{"/groups/1/expenses/new", "/setup"} {
		resp := a.get2(t, path)
		if cc := resp.Header.Get("Cache-Control"); resp.StatusCode != http.StatusSeeOther || cc != "no-store" {
			t.Errorf("%s: status %d, Cache-Control %q", path, resp.StatusCode, cc)
		}
	}
}
