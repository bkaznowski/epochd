package sdk

import (
	"regexp"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

func TestNameForTest(t *testing.T) {
	for test, want := range map[string]string{
		"TestBilling":                       "testbilling-",
		"TestBilling/leap_day,_2028":        "testbilling-leap-day-2028-",
		"Test_/__x__":                       "test-x-",
		"日本":                                "test-",
		"Test" + strings.Repeat("Long", 30): "test" + strings.Repeat("long", 13) + "-",
	} {
		got := nameForTest(test)
		if !regexp.MustCompile("^" + regexp.QuoteMeta(want) + "[a-z0-9]{6}$").MatchString(got) {
			t.Errorf("nameForTest(%q) = %q, want %q and six more characters", test, got, want)
		}
		if errs := validation.IsDNS1123Label(got); len(errs) > 0 {
			t.Errorf("nameForTest(%q) = %q, which the controller refuses: %v", test, got, errs)
		}
	}
	if a, b := nameForTest("TestX"), nameForTest("TestX"); a == b {
		t.Error("two runs of one test get the same name")
	}
}
