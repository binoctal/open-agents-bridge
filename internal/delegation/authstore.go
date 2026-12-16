package delegation

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// A standing authorization is evidence of words the user said in a
// conversation. The bridge records and shows it verbatim; no gate, round or
// report consumes it, and it never decides anything by itself.

const standingAuthorizationsFile = "standingauthorizations.json"

// Bounds of one standing authorization. The CLI and MCP help repeat these
// numbers; change them together with the constants.
const (
	MaxStandingAuthorizationScopeRunes    = 120
	MaxStandingAuthorizationUserSaidRunes = 500
)

// StandingAuthorization is one thing the user explicitly said, kept on this
// machine. UserSaid is stored exactly as it was given to the bridge.
type StandingAuthorization struct {
	ID       string    `json:"id"` // sa-xxxxxx
	Scope    string    `json:"scope"`
	UserSaid string    `json:"userSaid"`
	At       time.Time `json:"at"`
}

var standingAuthorizationIDPattern = regexp.MustCompile(`^sa-[a-z0-9]{6}$`)

// ValidStandingAuthorizationID tells whether s is a well-formed standing
// authorization id.
func ValidStandingAuthorizationID(s string) bool {
	return standingAuthorizationIDPattern.MatchString(s)
}

// NewStandingAuthorizationID mints an id: sa- plus six lower-case letters
// and digits.
func NewStandingAuthorizationID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 0, 9)
	out = append(out, 's', 'a', '-')
	for i := 0; i < 6; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			// The system random source is out of order; time still makes the
			// id unique, and ValidStandingAuthorizationID holds.
			n = big.NewInt(time.Now().UnixNano() % int64(len(alphabet)))
			time.Sleep(time.Microsecond)
		}
		out = append(out, alphabet[n.Int64()])
	}
	return string(out)
}

// ErrStandingAuthorizationProblem is the refusal of a record that cannot be
// written; its text is for the user as it is.
type ErrStandingAuthorizationProblem struct{ Reason string }

func (e *ErrStandingAuthorizationProblem) Error() string { return e.Reason }

func standingAuthorizationsPath(configDir string) string {
	return filepath.Join(configDir, standingAuthorizationsFile)
}

func validateStandingAuthorization(scope, userSaid string) error {
	switch {
	case strings.TrimSpace(scope) == "":
		return &ErrStandingAuthorizationProblem{Reason: "--scope 必填：说明这句授权覆盖什么范围"}
	case len([]rune(scope)) > MaxStandingAuthorizationScopeRunes:
		return &ErrStandingAuthorizationProblem{Reason: fmt.Sprintf("scope 不能超过 %d 码点", MaxStandingAuthorizationScopeRunes)}
	case strings.TrimSpace(userSaid) == "":
		return &ErrStandingAuthorizationProblem{Reason: "--user-said 必填：照抄用户在对话里的原话"}
	case len([]rune(userSaid)) > MaxStandingAuthorizationUserSaidRunes:
		return &ErrStandingAuthorizationProblem{Reason: fmt.Sprintf("user-said 不能超过 %d 码点", MaxStandingAuthorizationUserSaidRunes)}
	}
	return nil
}

// AddStandingAuthorization records one thing the user said. The words are
// stored as they arrive; the bridge does not write or rewrite them.
func AddStandingAuthorization(configDir, scope, userSaid string) (StandingAuthorization, error) {
	if err := validateStandingAuthorization(scope, userSaid); err != nil {
		return StandingAuthorization{}, err
	}
	var record StandingAuthorization
	err := updateLockedFile(standingAuthorizationsPath(configDir), func(current []byte) ([]byte, error) {
		all, err := unmarshalStandingAuthorizations(current)
		if err != nil {
			return nil, err
		}
		for {
			record = StandingAuthorization{ID: NewStandingAuthorizationID(), Scope: scope, UserSaid: userSaid, At: time.Now()}
			clash := false
			for _, other := range all {
				if other.ID == record.ID {
					clash = true
					break
				}
			}
			if !clash {
				break
			}
		}
		all = append(all, record)
		data, err := json.MarshalIndent(all, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	})
	if err != nil {
		return StandingAuthorization{}, err
	}
	return record, nil
}

func unmarshalStandingAuthorizations(data []byte) ([]StandingAuthorization, error) {
	all := []StandingAuthorization{}
	if len(data) == 0 {
		return all, nil
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s 读不了：%w", standingAuthorizationsFile, err)
	}
	return all, nil
}

// StandingAuthorizationsOf reads the records of this machine, oldest first;
// nil when there are none.
func StandingAuthorizationsOf(configDir string) ([]StandingAuthorization, error) {
	data, err := os.ReadFile(standingAuthorizationsPath(configDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return unmarshalStandingAuthorizations(data)
}

// RemoveStandingAuthorization removes one record by id. found is false when
// a well-formed id names no record.
func RemoveStandingAuthorization(configDir, id string) (found bool, err error) {
	if !ValidStandingAuthorizationID(id) {
		return false, &ErrStandingAuthorizationProblem{Reason: "id 必须是 sa- 加 6 位小写字母数字"}
	}
	err = updateLockedFile(standingAuthorizationsPath(configDir), func(current []byte) ([]byte, error) {
		all, err := unmarshalStandingAuthorizations(current)
		if err != nil {
			return nil, err
		}
		kept := make([]StandingAuthorization, 0, len(all))
		for _, record := range all {
			if record.ID == id {
				found = true
			} else {
				kept = append(kept, record)
			}
		}
		data, err := json.MarshalIndent(kept, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	})
	return found, err
}
