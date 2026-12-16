package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoNameFromBeforeTheRename keeps the old product name out of the
// code, scripts and docs. Only the one-time moves for installations from
// before 1.0.5 may name it, inside a block marked as a one-time move.
func TestNoNameFromBeforeTheRename(t *testing.T) {
	old := strings.ToLower("Whats" + "SIP")
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); path != "." && (strings.HasPrefix(name, ".") && name != ".github" || name == "private" || name == "node_modules" || name == "__pycache__") {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text, err := outsideOneTimeMoves(strings.ToLower(string(data)))
		if err != nil {
			t.Errorf("%s: %v", path, err)
		}
		if n := strings.Count(text, old); n > 0 {
			t.Errorf("%s names the product's old name %d times", path, n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// outsideOneTimeMoves returns text without each block that starts with a
// line marking where a one-time move begins and ends with the line marking
// where it ends.
func outsideOneTimeMoves(text string) (string, error) {
	var kept strings.Builder
	inside := false
	for _, line := range strings.SplitAfter(text, "\n") {
		switch {
		case strings.Contains(line, "one-time move: "+"begin"):
			if inside {
				return "", errors.New("one-time move begins twice")
			}
			inside = true
		case strings.Contains(line, "one-time move: "+"end"):
			if !inside {
				return "", errors.New("one-time move ends without a beginning")
			}
			inside = false
		case !inside:
			kept.WriteString(line)
		}
	}
	if inside {
		return "", errors.New("one-time move never ends")
	}
	return kept.String(), nil
}

func TestOutsideOneTimeMoves(t *testing.T) {
	begin, end := "# one-time move: "+"begin\n", "# one-time move: "+"end\n"
	got, err := outsideOneTimeMoves("a\n" + begin + "old\n" + end + "b\n")
	if err != nil || got != "a\nb\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, broken := range []string{begin, end, begin + begin} {
		if _, err := outsideOneTimeMoves(broken); err == nil {
			t.Errorf("%q was accepted", broken)
		}
	}
}

// TestFail2banMatchesTheLoginFailureLog keeps the fail2ban filter and the
// failed-sign-in log line in step, so a rename cannot silently switch off
// brute-force blocking.
func TestFail2banMatchesTheLoginFailureLog(t *testing.T) {
	filter, err := os.ReadFile("installers/linux/ringmeow-dashboard.conf")
	if err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile("dashboard.go")
	if err != nil {
		t.Fatal(err)
	}
	const message = "Ringmeow Dashboard authentication failed from"
	if !strings.Contains(string(filter), "%(__prefix_line)s"+message+" <ADDR>$") || !strings.Contains(string(code), `log.Printf("`+message+` %s", ip)`) {
		t.Fatal("the fail2ban filter no longer matches the failed sign-in log line")
	}
	if !strings.Contains(string(filter), "journalmatch = _SYSTEMD_UNIT=ringmeow.service\n") {
		t.Fatal("the fail2ban filter does not watch the ringmeow service")
	}
	if _, err := os.Stat("installers/linux/ringmeow.service"); err != nil {
		t.Fatal(err)
	}
}
