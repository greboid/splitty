package group

import (
	"fmt"

	"github.com/greboid/splitty/internal/user"
)

// KnownPerson is someone the user already shares a ledger with. Label is
// unique among them, so that submitting it identifies the person.
type KnownPerson struct {
	User  user.User
	Label string
}

// KnownPeople lists everyone the user shares a group or direct ledger with.
func (s *Store) KnownPeople(userID int64) ([]KnownPerson, error) {
	rows, err := s.DB.Query(`
		SELECT u.id, u.name, u.is_guest, g.kind, g.name
		FROM memberships me
		JOIN groups g ON g.id = me.group_id
		JOIN memberships o ON o.group_id = g.id AND o.user_id != me.user_id
		JOIN users u ON u.id = o.user_id
		WHERE me.user_id = ? AND g.deleted_at IS NULL
		ORDER BY u.id, CASE WHEN g.kind = 'direct' THEN 1 ELSE 0 END, g.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KnownPerson
	labels := map[string]int{}
	for rows.Next() {
		var p KnownPerson
		var kind, ledger string
		if err := rows.Scan(&p.User.ID, &p.User.Name, &p.User.IsGuest, &kind, &ledger); err != nil {
			return nil, err
		}
		if len(out) > 0 && out[len(out)-1].User.ID == p.User.ID {
			continue // labelled by the first ledger they share
		}
		if kind == KindDirect {
			ledger = "friend"
		}
		p.Label = fmt.Sprintf("%s (%s)", p.User.Name, ledger)
		labels[p.Label]++
		if n := labels[p.Label]; n > 1 {
			p.Label = fmt.Sprintf("%s %d", p.Label, n)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// KnownPerson finds a person by the label KnownPeople gave them.
func (s *Store) KnownPerson(userID int64, label string) (user.User, bool, error) {
	people, err := s.KnownPeople(userID)
	if err != nil {
		return user.User{}, false, err
	}
	for _, p := range people {
		if p.Label == label {
			return p.User, true, nil
		}
	}
	return user.User{}, false, nil
}
