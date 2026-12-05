package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDotEnvAndDefaults(t *testing.T) {
	for _, k := range []string{"WB_TOKEN", "WB_CONTENT_URL", "WB_MARKETPLACE_URL", "WB_COMMON_URL", "WB_WAREHOUSE_ID", "SYNC_INTERVAL"} {
		t.Setenv(k, "") // make sure nothing leaks from the real environment
		os.Unsetenv(k)
	}
	t.Setenv("WB_COMMON_URL", "https://from-env") // the environment wins over .env
	path := filepath.Join(t.TempDir(), ".env")
	content := "# comment\nexport WB_TOKEN='abc'\nWB_CONTENT_URL=\"https://content\"\nWB_MARKETPLACE_URL=https://market\n" +
		"WB_COMMON_URL=https://from-file\nWB_WAREHOUSE_ID=156810\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "abc" || c.ContentURL != "https://content" || c.CommonURL != "https://from-env" || c.WarehouseID != 156810 {
		t.Errorf("%+v", c)
	}
	if c.Interval != time.Minute || c.BatchSize != 1000 || !c.Verify || c.MultiBarcode != "sum" {
		t.Errorf("defaults: %+v", c)
	}
}

func TestReportsAllProblemsAtOnce(t *testing.T) {
	for _, k := range []string{"WB_TOKEN", "WB_CONTENT_URL", "WB_MARKETPLACE_URL", "WB_COMMON_URL", "WB_WAREHOUSE_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("SYNC_INTERVAL", "1s")
	t.Setenv("DUPLICATE_POLICY", "avg")
	_, err := Load()
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"WB_TOKEN", "WB_WAREHOUSE_ID", "SYNC_INTERVAL", "DUPLICATE_POLICY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

func TestWarehousesSetting(t *testing.T) {
	list, err := parseWarehouses("Основной:156810, Реутов:863112")
	if err != nil || len(list) != 2 || list[0] != (Warehouse{"Основной", 156810}) || list[1] != (Warehouse{"Реутов", 863112}) {
		t.Fatalf("got %v, %v", list, err)
	}
	for _, bad := range []string{"Основной", "Основной:abc", ":1", "А:1,А:2", "А:1,Б:1"} {
		if _, err := parseWarehouses(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}
