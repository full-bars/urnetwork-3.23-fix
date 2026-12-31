package urnettools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUserTimerIsWrittenWithTheAccountsRights(t *testing.T) {
	base := needRealRoot(t)
	account := timerFileAccount(Provider{User: "1000"}, true)
	if account == nil || account.uid != testUID || timerFileAccount(Provider{User: "1000"}, false) != nil {
		t.Fatalf("account = %+v", account)
	}
	units := filepath.Join(base, "home/units")
	system := filepath.Join(base, "system")
	for _, dir := range []string{units, system} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chownAll(t, testUID, filepath.Dir(units), units)
	link := filepath.Join(base, "home/link")
	if err := os.Symlink(system, link); err != nil {
		t.Fatal(err)
	}
	write := func(dir string) error {
		path := filepath.Join(dir, "x.timer")
		return account.run(func() error { return writeTimerUnitAtomic(path, "[Timer]\n") })
	}
	if err := write(units); err != nil || fileUID(t, filepath.Join(units, "x.timer")) != testUID {
		t.Fatalf("a normal timer: %v", err)
	}
	if err := write(link); err == nil {
		t.Fatal("root wrote a unit through the account's link")
	}
}
