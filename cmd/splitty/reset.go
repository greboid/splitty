package main

import (
	"errors"
	"fmt"

	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/config"
	"github.com/greboid/splitty/internal/user"
)

// resetPassword prints a one-time link for setting a new password. It is safe
// to run while the server is up.
func resetPassword(cfg *config.Config, email string) error {
	db, _, err := openDatabase(cfg)
	if err != nil {
		return err
	}
	defer db.Close()

	u, err := user.NewStore(db).ByEmail(email)
	if errors.Is(err, user.ErrNotFound) || err == nil && u.IsGuest {
		return fmt.Errorf("no account uses the email %q", email)
	}
	if err != nil {
		return err
	}
	token, err := (&auth.ResetStore{DB: db}).Create(u.ID)
	if err != nil {
		return err
	}
	fmt.Printf("Password reset for %s <%s>.\n", u.Name, u.Email)
	fmt.Printf("Add this path to your Splitty address and send it to them. It works once, for %.0f hours:\n\n", auth.ResetLifetime.Hours())
	fmt.Printf("/reset/%s\n", token)
	return nil
}
