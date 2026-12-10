package group

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/greboid/splitty/internal/balance"
	"github.com/greboid/splitty/internal/money"
	"github.com/greboid/splitty/internal/user"
)

// SettleForm is the data for the _settle template.
type SettleForm struct {
	GroupID int64
	MeID    int64
	Members []user.User
	FromID  int64
	ToID    int64
	Amount  string
	Date    string
	Open    bool
	Debts   string // JSON, lets main.js refill the amount for another pair
}

// SettleURL links to a ledger's settle form with a debt filled in.
func SettleURL(groupID int64, d balance.Debt) string {
	return fmt.Sprintf("/groups/%d?settle-from=%d&settle-to=%d#settle", groupID, d.From, d.To)
}

// YourSettleURL is where userID settles up: the form for their only debt in a
// ledger, or the list when there are several. Empty when they are settled.
func YourSettleURL(groupID, userID int64, debts []balance.Debt) string {
	link := ""
	for _, d := range debts {
		if d.From != userID && d.To != userID {
			continue
		}
		if link != "" {
			return "#to-settle"
		}
		link = SettleURL(groupID, d)
	}
	return link
}

// NewSettleForm fills in the debt chosen by a SettleURL query or, failing
// that, the most relevant one: what meID owes, then what they are owed.
func NewSettleForm(groupID, meID int64, members []user.User, debts []balance.Debt, query url.Values) SettleForm {
	f := SettleForm{GroupID: groupID, MeID: meID, Members: members, Date: time.Now().Format("2006-01-02")}

	isMember := map[int64]bool{}
	for _, m := range members {
		isMember[m.ID] = true
	}
	from, _ := strconv.ParseInt(query.Get("settle-from"), 10, 64)
	to, _ := strconv.ParseInt(query.Get("settle-to"), 10, 64)
	if from != to && isMember[from] && isMember[to] {
		f.FromID, f.ToID, f.Open = from, to, true
	} else {
		f.FromID, f.ToID = defaultPair(meID, members, debts)
	}

	type debt struct {
		From   int64  `json:"from"`
		To     int64  `json:"to"`
		Amount string `json:"amount"`
	}
	list := make([]debt, 0, len(debts))
	for _, d := range debts {
		amount := money.Format(d.Amount, "")
		list = append(list, debt{d.From, d.To, amount})
		if d.From == f.FromID && d.To == f.ToID {
			f.Amount = amount
		}
	}
	b, _ := json.Marshal(list)
	f.Debts = string(b)
	return f
}

func defaultPair(meID int64, members []user.User, debts []balance.Debt) (from, to int64) {
	for _, d := range debts {
		if d.From == meID {
			return d.From, d.To
		}
	}
	for _, d := range debts {
		if d.To == meID {
			return d.From, d.To
		}
	}
	if len(debts) > 0 {
		return debts[0].From, debts[0].To
	}
	for _, m := range members {
		if m.ID != meID {
			return meID, m.ID
		}
	}
	return meID, 0
}
