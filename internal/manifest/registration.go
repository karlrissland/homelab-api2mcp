package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode"
)

// RegistrationOwner identifies the installation that owns a registration.
type RegistrationOwner struct {
	App             string `json:"app"`
	Instance        string `json:"instance"`
	NamespaceUID    string `json:"namespaceUID"`
	Release         string `json:"release"`
	InstallationUID string `json:"installationUID"`
	RegistrationID  string `json:"registrationID"`
}

var registrationIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// Validate checks exact, non-whitespace owner identifiers without normalizing them.
func (o RegistrationOwner) Validate() error {
	for _, value := range []string{o.App, o.NamespaceUID, o.Release, o.InstallationUID, o.RegistrationID} {
		if value == "" || strings.ContainsFunc(value, unicode.IsSpace) {
			return errors.New("registration owner requires nonempty identifiers without whitespace")
		}
	}
	if strings.ContainsFunc(o.Instance, unicode.IsSpace) {
		return errors.New("registration owner instance must not contain whitespace")
	}
	if !registrationIDPattern.MatchString(o.RegistrationID) {
		return errors.New("registration owner registrationID must be a canonical lowercase identifier")
	}
	return nil
}

// RegistrationIdentity binds ownership to the actual persisted ConfigMap version.
type RegistrationIdentity struct {
	Owner           RegistrationOwner `json:"-"`
	UID             string            `json:"-"`
	ResourceVersion string            `json:"-"`
	Generation      string            `json:"-"`
	ConfigMapName   string            `json:"-"`
}

// RegistrationGeneration returns an opaque token bound to both object and version,
// or empty when either persisted identifier is missing.
func RegistrationGeneration(uid, rv string) string {
	if uid == "" || rv == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uid + "\x00" + rv))
	return hex.EncodeToString(sum[:])
}
