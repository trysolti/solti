// Reference syntax for the credential broker (trysolti §7.6): template
// env VALUES may carry ${secrets.NAME} (the project registry) and the
// store-colon extension ${vault:NAME} / ${aws_sm:NAME} / ${gcp_sm:NAME}
// / ${azure_keyvault:NAME} (external stores). Anything else that looks
// like a shell expansion (${VAR}) is NOT a broker reference and stays
// byte-for-byte untouched. References appear in env values only (§6.3).

package broker

import (
	"fmt"
	"regexp"
	"slices"
)

// refPattern matches ONLY the broker reference grammar; ${VAR} shell
// expansions never match (they have no known store namespace and use
// neither the registry dot nor the store colon).
var refPattern = regexp.MustCompile(`\$\{(?:(` + StoreRegistry + `)\.([a-z0-9_]+)|(` +
	StoreVault + `|` + StoreAWSSM + `|` + StoreGCPSM + `|` + StoreAzureKV + `):([A-Za-z0-9_][A-Za-z0-9_./-]*))\}`)

// parseValueRefs lists the references inside one env value in order of
// appearance.
func parseValueRefs(value string) []Ref {
	matches := refPattern.FindAllStringSubmatch(value, -1)
	out := make([]Ref, 0, len(matches))
	for _, m := range matches {
		if m[1] != "" {
			out = append(out, Ref{Store: m[1], Name: m[2]})
			continue
		}
		out = append(out, Ref{Store: m[3], Name: m[4]})
	}
	return out
}

// refLikePattern catches spellings that LOOK like broker references
// (store-namespace colon forms or ${secrets.…} dot forms). The dispatch
// parser ignores such tokens when they do not parse (shell ${VAR} must
// stay untouched); the CREATE path uses this lint to fail closed
// instead of silently embedding an unresolvable reference.
var refLikePattern = regexp.MustCompile(`\$\{[a-z0-9_]*[:.][^}]*\}`)

// MalformedRefs returns the ${...} tokens in env that look like broker
// references but do not parse as valid ones (unknown store namespace,
// or a ${secrets.X} whose name breaks the registry rule). The result is
// sorted: env is a map (Go iteration order is randomized), so callers
// like the CREATE-path lint that report only the first offender get a
// deterministic error message.
func MalformedRefs(env map[string]string) []string {
	var out []string
	for _, value := range env {
		for _, token := range refLikePattern.FindAllString(value, -1) {
			if refPattern.MatchString(token) {
				continue // parses cleanly — a valid reference
			}
			out = append(out, token)
		}
	}
	slices.Sort(out)
	return out
}

// Substitute replaces every reference occurrence in env with the
// resolved plaintext from resolved (keyed by Ref.String). A reference
// without a resolved value is an error — the caller fetched exactly the
// referenced set, so this can only indicate an internal bug.
func Substitute(env map[string]string, resolved map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(env))
	for key, value := range env {
		if len(parseValueRefs(value)) == 0 {
			out[key] = value
			continue
		}
		out[key] = refPattern.ReplaceAllStringFunc(value, func(match string) string {
			m := refPattern.FindStringSubmatch(match)
			store, name := m[1], m[2]
			if store == "" {
				store, name = m[3], m[4]
			}
			plain, ok := resolved[CanonicalRef(store, name)]
			if !ok {
				// Defensive: Resolve fetches every parsed ref first.
				panic(fmt.Sprintf("broker: unresolved reference %s", CanonicalRef(store, name)))
			}
			return plain
		})
	}
	return out, nil
}

// ValidateRefName checks the registry name rule (create/update path):
// ^[a-z0-9_]+$, bounded length. The regex below mirrors the
// project_secrets CHECK constraint.
var registryNamePattern = regexp.MustCompile(`^[a-z0-9_]{1,128}$`)

// ValidRegistryName reports whether name may be stored in
// project_secrets.
func ValidRegistryName(name string) bool { return registryNamePattern.MatchString(name) }
