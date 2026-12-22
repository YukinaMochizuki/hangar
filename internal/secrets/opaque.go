package secrets

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// opaqueKey is what an opaque secret's key may be: a file name under
// /run/secrets, as Kubernetes takes a Secret's keys.
var opaqueKey = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// MaxOpaqueKey bounds an opaque secret's key, in bytes, as Kubernetes
// bounds a Secret's; a file name is at most 255.
const MaxOpaqueKey = 253

// ValidOpaqueKey reports why name cannot be a key of an opaque secret, or
// nil if it can. A name starting with ".." is refused: the guest keeps
// its own entries under /run/secrets by such names, as the kubelet does
// its "..data" (docs/decisions/workload-secrets.md).
func ValidOpaqueKey(name string) error {
	if len(name) > MaxOpaqueKey {
		return fmt.Errorf("a key of %d bytes; at most %d", len(name), MaxOpaqueKey)
	}
	if name == "." || strings.HasPrefix(name, "..") || !opaqueKey.MatchString(name) {
		return fmt.Errorf("key %q must be a file name of letters, digits, '-', '_' and '.', neither \".\" nor starting with \"..\"", name)
	}
	return nil
}

// validateOpaque checks an opaque secret's data: at least one key, each a
// file name. Its errors name keys, never a value.
func validateOpaque(data map[string][]byte) error {
	if len(data) == 0 {
		return errors.New("an opaque secret's data holds at least one key")
	}
	for _, k := range slices.Sorted(maps.Keys(data)) {
		if err := ValidOpaqueKey(k); err != nil {
			return err
		}
	}
	return nil
}
