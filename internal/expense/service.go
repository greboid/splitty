package expense

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/money"
	"github.com/greboid/splitty/internal/user"
)

var (
	// ErrNoAccess means the group doesn't exist or the user isn't a member.
	ErrNoAccess = errors.New("no access to group")
	// ErrArchived means the group is archived and takes no new expenses.
	ErrArchived = errors.New("This group has been archived. Unarchive it to add expenses.")
)

// InvalidError is a validation failure; its message is fit to show the user.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

func invalid(msg string) error { return &InvalidError{Msg: msg} }

// Input is everything needed to build an expense. Split.MemberIDs is filled
// in by Service.Add from the group's members.
type Input struct {
	Description string
	Notes       string
	Category    string
	Date        string // YYYY-MM-DD
	ReceiptFile string
	Split       SplitInput
}

// ToInput validates the form and converts it to an Input.
func (f *ExpenseForm) ToInput(memberIDs []int64) (Input, string) {
	in, msg := f.ToSplitInput(memberIDs)
	return Input{
		Description: f.Description,
		Notes:       f.Notes,
		Category:    f.Category,
		Date:        f.Date,
		ReceiptFile: f.ReceiptFile,
		Split:       in,
	}, msg
}

// Build validates the input and assembles a share-complete Expense.
func Build(in Input, groupID, createdBy int64) (*Expense, error) {
	if in.Date == "" {
		return nil, invalid("Please pick a date.")
	}
	if _, err := time.Parse("2006-01-02", in.Date); err != nil {
		return nil, invalid("The date must be in YYYY-MM-DD format.")
	}
	if in.Description == "" {
		return nil, invalid("Please describe the expense.")
	}
	split := in.Split
	owed, err := split.ComputeOwed()
	if err != nil {
		return nil, invalid(err.Error())
	}
	category := in.Category
	if !validCategory(category) {
		category = "general"
	}
	e := &Expense{
		GroupID:     groupID,
		Description: in.Description,
		Notes:       in.Notes,
		Category:    category,
		Date:        in.Date,
		SplitMode:   split.Mode,
		ReceiptFile: in.ReceiptFile,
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
	for _, p := range split.Payers {
		shareFor(p.UserID).Paid = p.Amount
	}
	for uid := range owed {
		shareFor(uid).Owed = owed[uid]
	}
	// Weights cover people whose share rounded to zero, so that editing shows
	// the split as it was entered.
	switch split.Mode {
	case SplitEven:
		for _, uid := range split.Participants {
			shareFor(uid).Weight = 1
		}
	case SplitPercent:
		for uid, bp := range split.Percent {
			if bp != 0 {
				shareFor(uid).Weight = bp
			}
		}
	case SplitShares:
		for uid, n := range split.SharesWeight {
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

	for _, it := range split.Items {
		assignees := it.Assignees
		if it.AssignAll {
			assignees = append([]int64{}, split.MemberIDs...)
		}
		e.Items = append(e.Items, Item{Description: it.Description, Amount: it.Amount, Assignees: assignees})
	}
	return e, nil
}

// Service adds expenses on behalf of a user, for the web handlers and any
// other front end.
type Service struct {
	Store    *Store
	Activity *activity.Store
	Symbol   string // currency symbol for activity entries
}

// CanAdd reports whether the actor may add expenses to the group: nil,
// ErrNoAccess, ErrArchived or a database error.
func (s *Service) CanAdd(actor *user.User, groupID int64) error {
	ok, err := s.Store.IsMember(groupID, actor.ID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoAccess
	}
	archived, err := s.Store.Archived(groupID)
	if err != nil {
		return err
	}
	if archived {
		return ErrArchived
	}
	return nil
}

// Add creates an expense in a group the actor belongs to and records it in
// the activity feed. Errors are those of CanAdd, an *InvalidError, or a
// database error.
func (s *Service) Add(actor *user.User, groupID int64, in Input) (*Expense, error) {
	if err := s.CanAdd(actor, groupID); err != nil {
		return nil, err
	}
	members, err := s.Store.MemberList(groupID)
	if err != nil {
		return nil, err
	}
	in.Split.MemberIDs = memberIDList(members)
	e, err := Build(in, groupID, actor.ID)
	if err != nil {
		return nil, err
	}
	if err := s.Store.Insert(e); err != nil {
		return nil, err
	}
	// The expense is saved; a missing feed entry shouldn't report failure.
	if err := s.Activity.Append(groupID, e.ID, actor.ID, activity.ExpenseAdded,
		fmt.Sprintf("%s added “%s” (%s)", actor.Name, e.Description, money.Format(e.Total(), s.Symbol))); err != nil {
		slog.Error("activity append", "error", err)
	}
	return e, nil
}
