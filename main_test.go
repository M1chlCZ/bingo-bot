package main

import (
	"flag"
	"io"
	"os"
	"testing"

	"github.com/M1chlCZ/bingo-bot/logger"
	"github.com/M1chlCZ/bingo-bot/sentiment/assetfeed"
)

func TestAssetFeedSwitch(t *testing.T) {
	cases := []struct {
		name string
		env  string // ASSETFEED_ENABLED when the flags are defined
		late string // ASSETFEED_ENABLED after .env has been loaded
		args []string
		want bool
	}{
		{"nothing set", "", "", nil, false},
		{"environment", "true", "true", nil, true},
		{"only in .env", "", "true", nil, true},
		{"off in .env", "", "false", nil, false},
		{"flag alone", "", "", []string{"-assetfeed"}, true},
		{"flag overrides the environment", "true", "true", []string{"-assetfeed=false"}, false},
		{"flag overrides .env", "", "true", []string{"-assetfeed=false"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setOrUnset := func(value string) {
				t.Setenv(assetfeed.EnvAssetFeedEnabled, value)
				if value == "" {
					os.Unsetenv(assetfeed.EnvAssetFeedEnabled) // t.Setenv restores it
				}
			}
			setOrUnset(c.env)
			flags := flag.NewFlagSet("bot", flag.ContinueOnError)
			flags.SetOutput(io.Discard)
			value := flags.Bool("assetfeed", logger.EnvOrDefaultBool(assetfeed.EnvAssetFeedEnabled, false), "")
			if err := flags.Parse(c.args); err != nil {
				t.Fatal(err)
			}
			setOrUnset(c.late)
			if got := assetFeedEnabled(flags, *value); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}
