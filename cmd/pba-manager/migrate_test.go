package main

import (
	"bytes"
	"testing"

	"jogiken.com/internet/pba-manager/internal/pgtest"
)

func TestMigrateCommand(t *testing.T) {
	t.Setenv("PBA_PG_DSN", pgtest.New(t))
	defer func(old string) { configPath = old }(configPath)
	configPath = "../../deploy/config.yaml.example"

	for _, want := range []string{"applied 0001_init.sql\n", "already up to date\n"} {
		var out bytes.Buffer
		cmd := cmdMigrate()
		cmd.SetArgs([]string{})
		cmd.SetOut(&out)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Errorf("output %q, want %q", out.String(), want)
		}
	}
}
