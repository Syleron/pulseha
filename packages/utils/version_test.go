package utils

import "testing"

func TestSetVersionKeepsWhatTheBuildDidNotSet(t *testing.T) {
	version, build := Version, Build
	defer func() { Version, Build = version, build }()

	SetVersion("", "")
	if Version != version || Build != build {
		t.Errorf("an unset version became %q, %q", Version, Build)
	}
	SetVersion("1.2.3", "abc")
	if Version != "1.2.3" || Build != "abc" {
		t.Errorf("got %q, %q", Version, Build)
	}
}
