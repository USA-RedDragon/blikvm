// Package auth implements sessions, CSRF tokens, setup codes and login rate
// limiting. Passwords are the system's: the root helper checks them.
package auth

// ValidUser reports whether name can be used as a user name.
func ValidUser(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}
