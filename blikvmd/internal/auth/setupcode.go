package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"math/big"
	"strings"
)

// SetupAlphabet has no look-alike characters: 0/O, 1/I/L, 2/Z, 5/S, 8/B
// and U/V are left out. 23 symbols.
const SetupAlphabet = "ACDEFGHJKMNPQRTWXY34679"

// SetupCodeLen is the number of symbols in a setup code. 23^5 is
// 6,436,343 codes. The web package allows at most 5 wrong guesses per code
// from all clients together, so each code has a chance of about 1 in 1.3
// million to be guessed before it is replaced.
const SetupCodeLen = 5

// NewSetupCode returns a random code such as K7RWD.
func NewSetupCode() string {
	limit := big.NewInt(int64(len(SetupAlphabet)))
	var b strings.Builder
	for i := 0; i < SetupCodeLen; i++ {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic(err)
		}
		b.WriteByte(SetupAlphabet[n.Int64()])
	}
	return b.String()
}

// NormalizeSetupCode upper-cases s and drops dashes and white space.
func NormalizeSetupCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if r == '-' || r == ' ' || r == '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// SetupCodeMatches compares a typed code with the real one in constant time.
func SetupCodeMatches(typed, code string) bool {
	t, c := NormalizeSetupCode(typed), NormalizeSetupCode(code)
	return c != "" && len(t) == len(c) && subtle.ConstantTimeCompare([]byte(t), []byte(c)) == 1
}
