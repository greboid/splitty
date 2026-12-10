package group

import (
	"testing"

	"github.com/greboid/splitty/internal/expense"
)

func TestReceiptCarriesOlderMonthsForward(t *testing.T) {
	names := map[int64]string{1: "Alice", 2: "Bob"}
	bill := func(id int64, date string, payer, other int64) expense.Expense {
		return expense.Expense{ID: id, Description: "Bill", Date: date, Shares: []expense.Share{
			{UserID: payer, Paid: 1000, Owed: 500}, {UserID: other, Owed: 500},
		}}
	}
	expenses := []expense.Expense{
		{ID: 6, Description: "Payment from Bob to Alice", Date: "2020-06-02", Notes: "Cash", IsPayment: true,
			Shares: []expense.Share{{UserID: 2, Paid: 300}, {UserID: 1, Owed: 300}}},
		bill(5, "2020-06-01", 1, 2),
		bill(4, "2020-04-30", 2, 1),
		bill(3, "2020-03-01", 1, 2),
		bill(2, "2020-02-01", 1, 2),
		bill(1, "2019-03-01", 1, 2), // the same month a year earlier
	}

	r := NewReceipt(expenses, names, 1, false)
	if len(r.Months) != 3 || r.Months[0].Label != "June 2020" || len(r.Months[0].Lines) != 2 {
		t.Fatalf("months: %+v", r.Months)
	}
	if r.Older != 2 || r.Carried != 1000 || r.Total != 1200 {
		t.Errorf("older %d, carried %d, total %d; want 2, 1000, 1200", r.Older, r.Carried, r.Total)
	}
	sum := r.Carried
	for _, m := range r.Months {
		for _, l := range m.Lines {
			sum += l.Amount
		}
	}
	if sum != r.Total {
		t.Errorf("lines add up to %d, total says %d", sum, r.Total)
	}
	if l := r.Months[0].Lines[0]; l.Title != "Bob paid you" || l.Sub != "2 Jun" || l.Total != 0 || l.Note != "Cash" {
		t.Errorf("payment line: %+v", l)
	}
	if l := r.Months[1].Lines[0]; l.Sub != "30 Apr, Bob paid" || l.Total != 1000 {
		t.Errorf("bill line: %+v", l)
	}

	if all := NewReceipt(expenses, names, 1, true); all.Older != 0 || len(all.Months) != 5 || all.Total != r.Total {
		t.Errorf("full receipt: %+v", all)
	}
}

func TestReceiptMarksExpensesWithoutTheViewer(t *testing.T) {
	names := map[int64]string{1: "Alice", 2: "Bob", 3: "Carol"}
	expenses := []expense.Expense{
		{ID: 2, Date: "2020-06-02", Shares: []expense.Share{{UserID: 2, Paid: 1000}, {UserID: 3, Owed: 1000}}},
		{ID: 1, Date: "2020-06-01", Shares: []expense.Share{{UserID: 1, Paid: 500, Owed: 500}}},
	}
	lines := NewReceipt(expenses, names, 1, false).Months[0].Lines
	if lines[0].Involved || !lines[1].Involved {
		t.Errorf("involved: %v, %v; want false, true", lines[0].Involved, lines[1].Involved)
	}
}
