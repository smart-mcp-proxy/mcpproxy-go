package updatecheck

import (
	"errors"
	"os"
	"runtime/debug"
	"testing"
)

// testDetector returns a channelDetector with every probe stubbed to a
// "nothing detected" baseline so each table test flips exactly one signal.
func testDetector() *channelDetector {
	return &channelDetector{
		marker:         "",
		goos:           "linux",
		ldflagsVersion: "v1.0.0",
		execPath:       func() (string, error) { return "/home/user/bin/mcpproxy", nil },
		evalSymlinks:   func(p string) (string, error) { return p, nil },
		statFile:       func(string) error { return os.ErrNotExist },
		readBuildInfo:  func() (*debug.BuildInfo, bool) { return nil, false },
		rpmOwnsBinary:  func() bool { return false },
		getenv:         func(string) string { return "" },
	}
}

func TestDetectChannel_MarkerWins(t *testing.T) {
	tests := []struct {
		name   string
		marker string
		want   string
	}{
		{"docker marker", ChannelDocker, ChannelDocker},
		{"windows-installer marker", ChannelWindowsInstaller, ChannelWindowsInstaller},
		{"homebrew marker", ChannelHomebrew, ChannelHomebrew},
		{"unrecognized marker never guesses", "flatpak", ChannelUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDetector()
			d.marker = tt.marker
			// Poison a heuristic signal to prove the marker short-circuits:
			// a Homebrew path must NOT override an explicit marker.
			d.execPath = func() (string, error) { return "/opt/homebrew/bin/mcpproxy", nil }
			if got := d.detect(); got != tt.want {
				t.Errorf("detect() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetectChannel_Homebrew(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{"apple silicon prefix", "/opt/homebrew/bin/mcpproxy"},
		{"cellar path (intel mac)", "/usr/local/Cellar/mcpproxy/0.47.0/bin/mcpproxy"},
		{"linuxbrew prefix", "/home/linuxbrew/.linuxbrew/bin/mcpproxy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDetector()
			d.goos = "darwin"
			d.execPath = func() (string, error) { return tt.path, nil }
			if got := d.detect(); got != ChannelHomebrew {
				t.Errorf("detect() = %q, want %q", got, ChannelHomebrew)
			}
		})
	}
}

func TestDetectChannel_HomebrewResolvesSymlinks(t *testing.T) {
	// Intel-mac layout: /usr/local/bin/mcpproxy is a symlink into the Cellar.
	d := testDetector()
	d.goos = "darwin"
	d.execPath = func() (string, error) { return "/usr/local/bin/mcpproxy", nil }
	d.evalSymlinks = func(string) (string, error) {
		return "/usr/local/Cellar/mcpproxy/0.47.0/bin/mcpproxy", nil
	}
	if got := d.detect(); got != ChannelHomebrew {
		t.Errorf("detect() = %q, want %q", got, ChannelHomebrew)
	}
}

func TestDetectChannel_Docker(t *testing.T) {
	d := testDetector()
	d.statFile = func(p string) error {
		if p == "/.dockerenv" {
			return nil
		}
		return os.ErrNotExist
	}
	if got := d.detect(); got != ChannelDocker {
		t.Errorf("detect() = %q, want %q", got, ChannelDocker)
	}
}

func TestDetectChannel_DebRequiresBothSignals(t *testing.T) {
	dpkgList := "/var/lib/dpkg/info/mcpproxy.list"
	aptRepo := "/etc/apt/sources.list.d/mcpproxy.list"

	t.Run("path + dpkg entry + apt repo -> deb", func(t *testing.T) {
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == dpkgList || p == aptRepo {
				return nil
			}
			return os.ErrNotExist
		}
		if got := d.detect(); got != ChannelDeb {
			t.Errorf("detect() = %q, want %q", got, ChannelDeb)
		}
	})

	t.Run("standalone GitHub .deb without the apt repo -> unknown", func(t *testing.T) {
		// dpkg owns the binary, but without apt.mcpproxy.app configured the
		// apt upgrade command would be a no-op — degrade to unknown so the
		// release-page guidance is shown instead (FR-009).
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == dpkgList {
				return nil
			}
			return os.ErrNotExist
		}
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("dpkg entry without the path -> not deb", func(t *testing.T) {
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/local/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == dpkgList {
				return nil
			}
			return os.ErrNotExist
		}
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("path without any package db (AUR/manual copy) -> unknown", func(t *testing.T) {
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})
}

func TestDetectChannel_RPMRequiresBothSignals(t *testing.T) {
	yumRepo := "/etc/yum.repos.d/mcpproxy.repo"

	t.Run("path + rpmdb.sqlite + yum repo + rpm ownership -> rpm", func(t *testing.T) {
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == "/var/lib/rpm/rpmdb.sqlite" || p == yumRepo {
				return nil
			}
			return os.ErrNotExist
		}
		d.rpmOwnsBinary = func() bool { return true }
		if got := d.detect(); got != ChannelRPM {
			t.Errorf("detect() = %q, want %q", got, ChannelRPM)
		}
	})

	t.Run("path + legacy Packages db + yum repo + rpm ownership -> rpm", func(t *testing.T) {
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == "/var/lib/rpm/Packages" || p == yumRepo {
				return nil
			}
			return os.ErrNotExist
		}
		d.rpmOwnsBinary = func() bool { return true }
		if got := d.detect(); got != ChannelRPM {
			t.Errorf("detect() = %q, want %q", got, ChannelRPM)
		}
	})

	t.Run("rpm db present but package does not own the binary -> unknown", func(t *testing.T) {
		// Manual tarball copy to /usr/bin/mcpproxy on Fedora: the host RPM
		// database exists, but `rpm -qf` disowns the file. Suggesting
		// `dnf upgrade mcpproxy` here would be wrong (FR-009).
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == "/var/lib/rpm/rpmdb.sqlite" || p == yumRepo {
				return nil
			}
			return os.ErrNotExist
		}
		d.rpmOwnsBinary = func() bool { return false }
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("standalone GitHub .rpm without the yum repo -> unknown", func(t *testing.T) {
		// rpm owns the binary, but without rpm.mcpproxy.app configured the
		// dnf upgrade command has no candidate — degrade to unknown so the
		// release-page guidance is shown instead (FR-009).
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(p string) error {
			if p == "/var/lib/rpm/rpmdb.sqlite" {
				return nil
			}
			return os.ErrNotExist
		}
		d.rpmOwnsBinary = func() bool { return true }
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("both dpkg and rpm evidence is ambiguous -> unknown", func(t *testing.T) {
		d := testDetector()
		d.execPath = func() (string, error) { return "/usr/bin/mcpproxy", nil }
		d.statFile = func(string) error { return nil } // everything exists
		// Note statFile(nil-for-everything) also matches the container files,
		// which are checked first; scope it to the deb/rpm probes only.
		d.statFile = func(p string) error {
			if p == "/.dockerenv" || p == "/run/.containerenv" {
				return os.ErrNotExist
			}
			return nil
		}
		d.rpmOwnsBinary = func() bool { return true }
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})
}

func TestDetectChannel_DMG(t *testing.T) {
	d := testDetector()
	d.goos = "darwin"
	d.execPath = func() (string, error) {
		return "/Applications/MCPProxy.app/Contents/MacOS/mcpproxy", nil
	}
	if got := d.detect(); got != ChannelDMG {
		t.Errorf("detect() = %q, want %q", got, ChannelDMG)
	}

	t.Run("tray-staged core path -> dmg", func(t *testing.T) {
		// DMG reality: the tray stages the bundled core into Application
		// Support and runs it from there — that process is the one serving
		// /api/v1/info, so it must still classify as dmg.
		d := testDetector()
		d.goos = "darwin"
		d.execPath = func() (string, error) {
			return "/Users/dev/Library/Application Support/mcpproxy/bin/mcpproxy", nil
		}
		if got := d.detect(); got != ChannelDMG {
			t.Errorf("detect() = %q, want %q", got, ChannelDMG)
		}
	})

	t.Run("bundled core under Resources/bin -> dmg", func(t *testing.T) {
		d := testDetector()
		d.goos = "darwin"
		d.execPath = func() (string, error) {
			return "/Applications/MCPProxy.app/Contents/Resources/bin/mcpproxy", nil
		}
		if got := d.detect(); got != ChannelDMG {
			t.Errorf("detect() = %q, want %q", got, ChannelDMG)
		}
	})

	t.Run("staged-core path on linux is not dmg", func(t *testing.T) {
		d := testDetector()
		d.goos = "linux"
		d.execPath = func() (string, error) {
			return "/home/dev/Library/Application Support/mcpproxy/bin/mcpproxy", nil
		}
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("app bundle path on linux is not dmg", func(t *testing.T) {
		d := testDetector()
		d.goos = "linux"
		d.execPath = func() (string, error) {
			return "/opt/whatever.app/Contents/MacOS/mcpproxy", nil
		}
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})
}

func TestDetectChannel_GoInstall(t *testing.T) {
	buildInfo := func(mainVersion string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) {
			bi := &debug.BuildInfo{}
			bi.Main.Version = mainVersion
			return bi, true
		}
	}

	t.Run("no ldflags version + stamped module version -> go-install", func(t *testing.T) {
		d := testDetector()
		// Traced reality: a `go install …@latest` build carries no
		// -X httpapi.buildVersion ldflag, so the checker receives the
		// "development" default (internal/server/server.go SetVersion path).
		d.ldflagsVersion = "development"
		d.readBuildInfo = buildInfo("v0.47.0")
		if got := d.detect(); got != ChannelGoInstall {
			t.Errorf("detect() = %q, want %q", got, ChannelGoInstall)
		}
	})

	t.Run("pseudo-version from go install @commit -> go-install", func(t *testing.T) {
		d := testDetector()
		d.ldflagsVersion = "development"
		d.readBuildInfo = buildInfo("v0.0.0-20260701123456-abcdef123456")
		if got := d.detect(); got != ChannelGoInstall {
			t.Errorf("detect() = %q, want %q", got, ChannelGoInstall)
		}
	})

	t.Run("local go build ((devel)) -> unknown", func(t *testing.T) {
		d := testDetector()
		d.ldflagsVersion = "development"
		d.readBuildInfo = buildInfo("(devel)")
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("release build with ldflags version -> not go-install", func(t *testing.T) {
		d := testDetector()
		d.ldflagsVersion = "v0.47.0"
		d.readBuildInfo = buildInfo("v0.47.0")
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})

	t.Run("no build info -> unknown", func(t *testing.T) {
		d := testDetector()
		d.ldflagsVersion = "development"
		d.readBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }
		if got := d.detect(); got != ChannelUnknown {
			t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
		}
	})
}

func TestPromoteGoInstallVersion(t *testing.T) {
	buildInfo := func(mainVersion string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) {
			bi := &debug.BuildInfo{}
			bi.Main.Version = mainVersion
			return bi, true
		}
	}

	t.Run("go-install promotes tagged module version", func(t *testing.T) {
		// Without the promotion, c.version stays "development" and
		// Start/CheckNow skip checks — the go-install channel would never
		// see update info at all.
		got := promoteGoInstallVersion("development", ChannelGoInstall, buildInfo("v0.47.0"))
		if got != "v0.47.0" {
			t.Errorf("promoteGoInstallVersion() = %q, want %q", got, "v0.47.0")
		}
	})

	t.Run("go-install promotes pseudo-version", func(t *testing.T) {
		pseudo := "v0.47.1-0.20260701123456-abcdef123456"
		got := promoteGoInstallVersion("development", ChannelGoInstall, buildInfo(pseudo))
		if got != pseudo {
			t.Errorf("promoteGoInstallVersion() = %q, want %q", got, pseudo)
		}
	})

	t.Run("go install build in a container keeps its version checks", func(t *testing.T) {
		// A container signal turns the channel into docker; the module
		// version must still replace "development" or checks are skipped.
		got := promoteGoInstallVersion("development", ChannelDocker, buildInfo("v0.47.0"))
		if got != "v0.47.0" {
			t.Errorf("promoteGoInstallVersion() = %q, want %q", got, "v0.47.0")
		}
	})

	t.Run("stamped docker build keeps the ldflags version", func(t *testing.T) {
		got := promoteGoInstallVersion("v0.47.0", ChannelDocker, buildInfo("v0.46.0"))
		if got != "v0.47.0" {
			t.Errorf("promoteGoInstallVersion() = %q, want %q", got, "v0.47.0")
		}
	})

	t.Run("other channels keep the ldflags version", func(t *testing.T) {
		got := promoteGoInstallVersion("v0.47.0", ChannelHomebrew, buildInfo("v0.46.0"))
		if got != "v0.47.0" {
			t.Errorf("promoteGoInstallVersion() = %q, want %q", got, "v0.47.0")
		}
	})

	t.Run("unusable build info keeps the original version", func(t *testing.T) {
		for name, rbi := range map[string]func() (*debug.BuildInfo, bool){
			"no build info": func() (*debug.BuildInfo, bool) { return nil, false },
			"devel version": buildInfo("(devel)"),
			"empty version": buildInfo(""),
		} {
			if got := promoteGoInstallVersion("development", ChannelGoInstall, rbi); got != "development" {
				t.Errorf("%s: promoteGoInstallVersion() = %q, want %q", name, got, "development")
			}
		}
	})
}

func TestDetectChannel_ExecPathErrorFallsThrough(t *testing.T) {
	d := testDetector()
	d.execPath = func() (string, error) { return "", errors.New("no exec path") }
	if got := d.detect(); got != ChannelUnknown {
		t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
	}
}

func TestDetectChannel_EvalSymlinksErrorUsesRawPath(t *testing.T) {
	d := testDetector()
	d.goos = "darwin"
	d.execPath = func() (string, error) { return "/opt/homebrew/bin/mcpproxy", nil }
	d.evalSymlinks = func(string) (string, error) { return "", errors.New("boom") }
	if got := d.detect(); got != ChannelHomebrew {
		t.Errorf("detect() = %q, want %q", got, ChannelHomebrew)
	}
}

func TestDetectChannel_DefaultUnknown(t *testing.T) {
	if got := testDetector().detect(); got != ChannelUnknown {
		t.Errorf("detect() = %q, want %q", got, ChannelUnknown)
	}
}

// A container is not always Docker: containerd under Kubernetes and Podman
// create no /.dockerenv. Each signal alone must resolve to the docker channel,
// also for a tarball-stamped binary (the personal image copies the release
// archive binary), so `mcpproxy update` never offers a self-update there.
func TestDetectChannel_ContainerSignals(t *testing.T) {
	tests := []struct {
		name string
		file string
		env  map[string]string
		want string
	}{
		{name: "podman containerenv", file: "/run/.containerenv", want: ChannelDocker},
		{name: "kubernetes service env", env: map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"}, want: ChannelDocker},
		{name: "image marker", env: map[string]string{installChannelEnv: "docker"}, want: ChannelDocker},
		{name: "image marker is trimmed and case-insensitive", env: map[string]string{installChannelEnv: " Docker "}, want: ChannelDocker},
		// The variable can only say "container". Any other value is ignored, so
		// it can never switch a package-manager install to self-update.
		{name: "env cannot claim tarball", env: map[string]string{installChannelEnv: "tarball"}, want: ChannelUnknown},
		{name: "env cannot claim homebrew", env: map[string]string{installChannelEnv: "homebrew"}, want: ChannelUnknown},
		{name: "empty kubernetes env", env: map[string]string{"KUBERNETES_SERVICE_HOST": ""}, want: ChannelUnknown},
		{name: "no signal", want: ChannelUnknown},
	}
	for _, tt := range tests {
		for _, marker := range []string{"", ChannelTarball} {
			t.Run(tt.name+"/marker="+marker, func(t *testing.T) {
				d := testDetector()
				d.marker = marker
				d.statFile = func(p string) error {
					if tt.file != "" && p == tt.file {
						return nil
					}
					return os.ErrNotExist
				}
				d.getenv = func(k string) string { return tt.env[k] }
				want := tt.want
				if want == ChannelUnknown && marker == ChannelTarball {
					want = ChannelTarball
				}
				if got := d.detect(); got != want {
					t.Errorf("detect() = %q, want %q", got, want)
				}
			})
		}
	}
}

// A container variable in the environment of a macOS app install changes
// nothing: `mcpproxy update` reports dmg from the path, and the daemon must agree.
func TestDetectChannel_DMGBeatsContainerEnv(t *testing.T) {
	for _, path := range []string{
		"/Applications/mcpproxy.app/Contents/MacOS/mcpproxy",
		"/Applications/mcpproxy.app/Contents/Resources/bin/mcpproxy",
		"/Users/u/Library/Application Support/mcpproxy/bin/mcpproxy",
	} {
		for _, env := range []string{"KUBERNETES_SERVICE_HOST", installChannelEnv} {
			d := testDetector()
			d.goos = "darwin"
			d.execPath = func() (string, error) { return path, nil }
			d.getenv = func(k string) string {
				if k == env {
					return "docker"
				}
				return ""
			}
			if got := d.detect(); got != ChannelDMG {
				t.Errorf("%s with %s: detect() = %q, want %q", path, env, got, ChannelDMG)
			}
		}
	}
}

// Homebrew still wins over a container signal, as it does over /.dockerenv.
func TestDetectChannel_HomebrewBeatsContainerEnv(t *testing.T) {
	d := testDetector()
	d.execPath = func() (string, error) { return "/home/linuxbrew/.linuxbrew/bin/mcpproxy", nil }
	d.getenv = func(k string) string {
		if k == "KUBERNETES_SERVICE_HOST" {
			return "10.0.0.1"
		}
		return ""
	}
	if got := d.detect(); got != ChannelHomebrew {
		t.Errorf("detect() = %q, want %q", got, ChannelHomebrew)
	}
}
