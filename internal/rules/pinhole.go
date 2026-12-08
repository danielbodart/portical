package rules

import (
	"fmt"
	"strings"

	"github.com/danielbodart/portical/internal/model"
)

// ParsePinholes reads a pinhole declaration such as `8888/tcp,published`.
//
// The grammar is Parse's, less the one thing a pinhole cannot do: it lets
// traffic through to an address and port without rewriting either, so a term
// that changes the port is an error and opens nothing. Opening the internal
// port instead would expose a port other than the one that was asked for.
//
// Each term is parsed on its own. Parse keeps the first of two rules for one
// external port, so in `9999:8888,9999` the term that is refused would
// otherwise hide the one that is fine.
func ParsePinholes(value string) Terms {
	var terms Terms
	var found []model.Rule

	for _, raw := range strings.Split(value, ",") {
		term := Parse(raw)
		terms.Published = terms.Published || term.Published
		terms.Errors = append(terms.Errors, term.Errors...)
		if len(term.Rules) == 0 {
			continue
		}
		// A term with no protocol is two rules, with the same ports.
		if rule := term.Rules[0]; rule.ExternalPort != rule.InternalPort {
			terms.Errors = append(terms.Errors, fmt.Sprintf(
				"pinhole '%s' changes the port, which a pinhole cannot do - opening nothing for it. "+
					"Write the port the service listens on, such as %d", strings.TrimSpace(raw), rule.InternalPort))
			continue
		}
		found = append(found, term.Rules...)
	}

	terms.Rules = Collapse(found)
	return terms
}
