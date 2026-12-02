package cloud

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
)

// A native child exercises the real managed transport on both operating
// systems. The fixture travels beside its executable because managed children
// intentionally do not inherit arbitrary environment variables.
type cliFixture struct {
	Envelope string
	Exit     int
	Download string
	Body     []byte
	Args     []string
	Stdin    []byte
	Uploads  map[string][]byte
}

const cliFixtureMarker = "cloud-cli-fixture.json"

var cliFixtureBinary struct {
	sync.Once
	dir, path string
	err       error
}

func TestMain(m *testing.M) {
	exe, err := os.Executable()
	if err == nil {
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(exe), cliFixtureMarker)); err == nil {
			var fixture cliFixture
			if json.Unmarshal(raw, &fixture) != nil {
				os.Exit(98)
			}
			stdin, err := io.ReadAll(os.Stdin)
			if err != nil || fixture.Stdin != nil && !bytes.Equal(stdin, fixture.Stdin) || fixture.Args != nil && !slices.Equal(os.Args[1:], fixture.Args) {
				os.Exit(97)
			}
			if fixture.Uploads != nil {
				files, err := os.ReadDir(".")
				if err != nil || len(files) != len(fixture.Uploads) {
					os.Exit(95)
				}
				for name, expected := range fixture.Uploads {
					info, err := os.Lstat(name)
					if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
						os.Exit(94)
					}
					if actual, err := os.ReadFile(name); err != nil || !bytes.Equal(actual, expected) {
						os.Exit(93)
					}
				}
			}
			if fixture.Download != "" {
				if err := os.WriteFile(fixture.Download, fixture.Body, 0600); err != nil {
					os.Exit(96)
				}
			}
			fmt.Print(fixture.Envelope)
			os.Exit(fixture.Exit)
		}
	}
	code := m.Run()
	if cliFixtureBinary.dir != "" {
		_ = os.RemoveAll(cliFixtureBinary.dir)
	}
	os.Exit(code)
}

func fakeCLI(t *testing.T, envelope string, exit int, download string, body []byte) string {
	t.Helper()
	return fakeCLIWith(t, cliFixture{Envelope: envelope, Exit: exit, Download: download, Body: body})
}

func fakeCLIWith(t *testing.T, fixture cliFixture) string {
	t.Helper()
	cliFixtureBinary.Do(func() {
		cliFixtureBinary.dir, cliFixtureBinary.err = os.MkdirTemp("", "cloud-native-cli-")
		if cliFixtureBinary.err != nil {
			return
		}
		cliFixtureBinary.path = filepath.Join(cliFixtureBinary.dir, "cli.exe")
		exe, err := os.Executable()
		if err != nil {
			cliFixtureBinary.err = err
			return
		}
		in, err := os.Open(exe)
		if err != nil {
			cliFixtureBinary.err = err
			return
		}
		defer in.Close()
		out, err := os.OpenFile(cliFixtureBinary.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if err != nil {
			cliFixtureBinary.err = err
			return
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			cliFixtureBinary.err = copyErr
		} else {
			cliFixtureBinary.err = closeErr
		}
	})
	if cliFixtureBinary.err != nil {
		t.Fatal(cliFixtureBinary.err)
	}
	dir := t.TempDir()
	name := filepath.Join(dir, "cli.exe")
	if err := os.Link(cliFixtureBinary.path, name); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, cliFixtureMarker), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return name
}
