package apple

import (
	"errors"
	"fmt"
)

var (
	// ErrAuthRequired: Apple ended the session. Not a network failure.
	ErrAuthRequired = errors.New("iCloud needs you to sign in again")
	// ErrTwoFactor: the password was right, a code is still needed.
	ErrTwoFactor = errors.New("a verification code is needed")
	// ErrLogin: Apple rejected the Apple ID or password. Never retried.
	ErrLogin = errors.New("sign-in rejected")
	// ErrTerms: new iCloud terms must be accepted on icloud.com.
	ErrTerms = errors.New("Apple needs you to accept new iCloud terms at icloud.com")
	// ErrNoPhone: the account has no trusted phone number for SMS.
	ErrNoPhone = errors.New("no trusted phone number on this account")
	// ErrPrompt: the trusted-device prompt could not be started.
	ErrPrompt = errors.New("the trusted-device prompt failed")
	// ErrIncomplete: a folder listing was cut short.
	ErrIncomplete = errors.New("incomplete iCloud listing")
	// ErrBundle: a macOS package, which iCloud only serves as a zip.
	ErrBundle = errors.New("a Mac document bundle, which cannot be synced safely")
)

// APIError is a refusal from Apple, including an error payload inside a 200.
type APIError struct {
	Status int
	Code   string
	Reason string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("iCloud: %s (HTTP %d", e.Reason, e.Status)
	if e.Code != "" {
		s += ", code " + e.Code
	}
	return s + ")"
}

// Temporary reports a server-side fault worth another try at the next check.
func (e *APIError) Temporary() bool {
	switch e.Status {
	case 429, 502, 503, 504:
		return true
	}
	return false
}
