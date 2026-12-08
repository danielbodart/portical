package rules

import (
	"reflect"
	"testing"

	"github.com/danielbodart/portical/internal/model"
)

func TestAPinholeIsAnyTermThatKeepsThePort(t *testing.T) {
	for _, c := range []struct {
		value string
		want  []model.Rule
	}{
		{"8888", []model.Rule{rule(8888, 8888, model.TCP), rule(8888, 8888, model.UDP)}},
		{"8888/tcp", []model.Rule{rule(8888, 8888, model.TCP)}},
		{"8888:8888/udp", []model.Rule{rule(8888, 8888, model.UDP)}},
		{" 8888/tcp , 9999/udp ,", []model.Rule{rule(8888, 8888, model.TCP), rule(9999, 9999, model.UDP)}},
		{"8888,8888/tcp", []model.Rule{rule(8888, 8888, model.TCP), rule(8888, 8888, model.UDP)}},
	} {
		t.Run(c.value, func(t *testing.T) {
			terms := ParsePinholes(c.value)
			assertRules(t, terms.Rules, c.want...)
			if terms.Published || len(terms.Errors) != 0 {
				t.Errorf("got %+v", terms)
			}
		})
	}
}

const changesThePort = "pinhole '9999:8888' changes the port, which a pinhole cannot do - opening nothing for it. " +
	"Write the port the service listens on, such as 8888"

func TestAPinholeThatChangesThePortIsAnErrorAndOpensNothing(t *testing.T) {
	terms := ParsePinholes("9999:8888")
	assertRules(t, terms.Rules)
	if !reflect.DeepEqual(terms.Errors, []string{changesThePort}) {
		t.Errorf("got %q", terms.Errors)
	}
}

// Parse alone would keep 9999:8888 as the first claim on 9999 and drop the
// term that is fine.
func TestARefusedPinholeDoesNotHideAnotherOnTheSamePort(t *testing.T) {
	terms := ParsePinholes("9999:8888,9999/tcp,published")
	assertRules(t, terms.Rules, rule(9999, 9999, model.TCP))
	if !terms.Published {
		t.Error("want published")
	}
	if !reflect.DeepEqual(terms.Errors, []string{changesThePort}) {
		t.Errorf("got %q", terms.Errors)
	}
}

func TestAnUnreadablePinholeIsAnError(t *testing.T) {
	terms := ParsePinholes("8O8O,8080/tcp")
	assertRules(t, terms.Rules, rule(8080, 8080, model.TCP))
	if !reflect.DeepEqual(terms.Errors, []string{"ignoring unrecognised rule '8O8O'"}) {
		t.Errorf("got %q", terms.Errors)
	}
}
