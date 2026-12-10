package group

import (
	"strings"
	"time"

	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/money"
)

// receiptMonths is how many months of expenses a receipt shows before the
// rest are summed up in one carried-forward line.
const receiptMonths = 3

// Receipt is a ledger from one person's side: what each expense did to their
// balance, adding up to Total.
type Receipt struct {
	Months  []ReceiptMonth // newest first
	Older   int            // expenses left out of Months
	Carried int64          // their combined effect
	All     bool           // everything was asked for
	Total   int64
}

type ReceiptMonth struct {
	Label string
	Lines []ReceiptLine
}

type ReceiptLine struct {
	ExpenseID int64
	Title     string
	Sub       string
	Amount    int64
	Involved  bool // userID paid or owes some of it
}

// NewReceipt builds userID's receipt from expenses sorted newest first.
func NewReceipt(expenses []expense.Expense, names map[int64]string, userID int64, all bool) Receipt {
	r := Receipt{All: all}
	month := ""
	for _, e := range expenses {
		var impact int64
		involved := false
		for _, s := range e.Shares {
			if s.UserID == userID {
				impact = s.Paid - s.Owed
				involved = s.Paid != 0 || s.Owed != 0
			}
		}
		r.Total += impact

		m := e.Date[:min(len(e.Date), len("2006-01"))]
		if m != month && (all || len(r.Months) < receiptMonths) {
			r.Months = append(r.Months, ReceiptMonth{Label: monthLabel(e.Date)})
			month = m
		}
		if m != month {
			r.Older++
			r.Carried += impact
			continue
		}
		last := &r.Months[len(r.Months)-1]
		last.Lines = append(last.Lines, receiptLine(e, names, userID, impact, involved))
	}
	return r
}

func receiptLine(e expense.Expense, names map[int64]string, userID, impact int64, involved bool) ReceiptLine {
	line := ReceiptLine{ExpenseID: e.ID, Title: e.Description, Amount: impact, Involved: involved}
	day := e.Date
	if t, err := time.Parse(time.DateOnly, e.Date); err == nil {
		day = t.Format("2 Jan")
	}
	if e.IsPayment {
		line.Title = e.PaymentTitle(names, userID)
		line.Sub = day
		if impact == 0 {
			line.Sub += ", " + money.Format(e.Total(), "")
		}
		if e.Notes != "" {
			line.Sub += ", " + e.Notes
		}
		return line
	}
	var payers []string
	for _, s := range e.Payers() {
		if s.UserID == userID {
			payers = append(payers, "you")
		} else {
			payers = append(payers, names[s.UserID])
		}
	}
	line.Sub = day + ", " + strings.Join(payers, " and ") + " paid " + money.Format(e.Total(), "")
	return line
}

func monthLabel(date string) string {
	t, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return date
	}
	if t.Year() == time.Now().Year() {
		return t.Format("January")
	}
	return t.Format("January 2006")
}
