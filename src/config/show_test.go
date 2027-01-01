package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/testutil"
)

func TestConfigWithSourcesIncludesOutputEnvironmentSource(t *testing.T) {
	t.Setenv("COUNTRIES_OUTPUT_EMOJI", "")
	configPath := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(configPath, []byte("terminal:\n  color: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COUNTRIES_OUTPUT_COLOR", "yes")
	output, err := ConfigWithSources(configPath, CommandOptions{})
	if err != nil {
		t.Fatalf("ConfigWithSources() error = %v", err)
	}
	for _, expected := range []string{"terminal:", "color: true", `"terminal.color": "COUNTRIES_OUTPUT_COLOR"`, "COUNTRIES_OUTPUT_COLOR:", "value: \"true\"", "source: \"environment\""} {
		if !strings.Contains(output, expected) {
			t.Errorf("ConfigWithSources() output does not contain %q:\n%s", expected, output)
		}
	}
}

func TestConfigWithSourcesMasksSecretValuesWithAsterisks(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	configPath := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "backup:\n  encryption:\n    password: backup-" + "secret-value\ndb:\n  url: post" + "gres://dbuser:database-secret-value@localhost/countries\n"
	if err := os.WriteFile(configPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := ConfigWithSources(configPath, CommandOptions{})
	if err != nil {
		t.Fatalf("ConfigWithSources() error = %v", err)
	}
	if strings.Count(output, "********") < 2 {
		t.Fatalf("config output did not mask secrets with asterisks: %s", output)
	}
	for _, secret := range []string{"backup-secret-value", "database-secret-value", "[redacted]", "%5Bredacted%5D"} {
		if strings.Contains(output, secret) {
			t.Errorf("config output contains secret or internal redaction marker %q", secret)
		}
	}
}

func TestConfigWithSourcesFlagPrecedenceAndPathEnvironment(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "")
	t.Setenv("COUNTRIES_OUTPUT_EMOJI", "")
	t.Setenv("PORT", "8100")
	t.Setenv("DATA_DIR", "/environment/data")
	t.Setenv("DATABASE_DIR", "/environment/sqlite")
	configPath := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(configPath, []byte("terminal:\n  color: false\n  emoji: true\nserver:\n  port: \"8000\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := CommandOptions{Port: "9000", Color: "yes", ColorSet: true}
	output, err := ConfigWithSources(configPath, command)
	if err != nil {
		t.Fatalf("ConfigWithSources() error = %v", err)
	}
	for _, expected := range []string{"9000", `"server.port": "--port"`, "color: true", `"terminal.color": "--color"`, "DATABASE_DIR:", `value: "/environment/sqlite"`, `source: "environment"`, "DATA_DIR:", `value: "/environment/data"`} {
		if !strings.Contains(output, expected) {
			t.Errorf("ConfigWithSources() output does not contain %q:\n%s", expected, output)
		}
	}
	contents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "color: false") || !strings.Contains(string(contents), "emoji: true") {
		t.Fatalf("effective output overrides changed saved configuration: %s", contents)
	}
}

func TestConfigWithSourcesOutputSafetyOverrides(t *testing.T) {
	for _, test := range []struct {
		name            string
		noColor         string
		term            string
		command         CommandOptions
		config          string
		colorEnv        string
		wantColor       string
		wantEmoji       string
		wantColorSource string
	}{
		{name: "no color", noColor: "1", term: "xterm", command: CommandOptions{Color: "yes", ColorSet: true}, wantColor: "color: false", wantEmoji: "emoji: false", wantColorSource: `"terminal.color": "NO_COLOR"`},
		{name: "dumb terminal", term: "dumb", wantColor: "color: false", wantEmoji: "emoji: false", wantColorSource: `"terminal.color": "TERM"`},
		{name: "flag overrides dumb terminal", term: "dumb", command: CommandOptions{Color: "on", ColorSet: true}, wantColor: "color: true", wantEmoji: "emoji: false", wantColorSource: `"terminal.color": "--color"`},
		{name: "automatic output", term: "xterm", config: "terminal:\n  color: auto\n", wantColor: "color: auto", wantEmoji: "emoji: auto", wantColorSource: `"terminal.color": "server.yml"`},
		{name: "automatic color environment", term: "xterm", colorEnv: "auto", wantColor: "color: auto", wantEmoji: "emoji: true", wantColorSource: `"terminal.color": "COUNTRIES_OUTPUT_COLOR"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", test.noColor)
			t.Setenv("TERM", test.term)
			t.Setenv("COUNTRIES_OUTPUT_COLOR", test.colorEnv)
			t.Setenv("COUNTRIES_OUTPUT_EMOJI", "")
			configPath := filepath.Join(testutil.TempDir(t), "server.yml")
			contents := test.config
			if contents == "" {
				contents = "terminal:\n  color: true\n  emoji: true\n"
			}
			if err := os.WriteFile(configPath, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := ConfigWithSources(configPath, test.command)
			if err != nil {
				t.Fatalf("ConfigWithSources() error = %v", err)
			}
			wantColorSource := strings.Replace(test.wantColorSource, "server.yml", configPath, 1)
			for _, expected := range []string{test.wantColor, test.wantEmoji, wantColorSource} {
				if !strings.Contains(output, expected) {
					t.Errorf("ConfigWithSources() output does not contain %q:\n%s", expected, output)
				}
			}
		})
	}
}
