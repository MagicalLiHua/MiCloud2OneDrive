package config

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDefaults(t *testing.T) {
	dir := t.TempDir()
	want := Config{
		ListenAddr: "127.0.0.1:16888", DataDir: dir, Provider: "onedrive", Region: "global",
		NetDial: NetDialConfig{ChunkBytes: 5 << 20, DownloadConcurrency: 4, ProbeTimeoutMs: 2500},
		Gallery: GalleryConfig{
			Mode: "off", AllowChanges: false, MaxFileBytes: 8 << 20,
			MaxItemsPerMinute: 60, MaxBytesPerDay: 16 << 30, AppFolderRoot: "MiCloud", StorageNamespace: "root",
		},
	}
	if got := Default(dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("Default() = %+v, want %+v", got, want)
	}
	got := Config{DataDir: dir}
	got.ApplyDefaults()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ApplyDefaults() = %+v, want %+v", got, want)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("invalid defaults: %v", err)
	}

	got = Config{
		DataDir: dir, Region: "21vianet", ListenAddr: "[::1]:9000",
		NetDial: NetDialConfig{ChunkBytes: ChunkAlignment, DownloadConcurrency: 2},
		Gallery: GalleryConfig{Mode: "steady", AllowChanges: true, AppFolderRoot: "Test"},
	}
	want.Region, want.ListenAddr = got.Region, got.ListenAddr
	want.NetDial.ChunkBytes, want.NetDial.DownloadConcurrency = ChunkAlignment, 2
	want.Gallery.Mode, want.Gallery.AllowChanges, want.Gallery.AppFolderRoot = "steady", true, "Test"
	got.ApplyDefaults()
	got.ApplyDefaults()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("repeated defaults on partial config = %+v, want %+v", got, want)
	}
}

func TestValidate(t *testing.T) {
	base := Default(t.TempDir())
	for _, addr := range []string{"localhost:80", "127.0.0.2:9000", "[::1]:9000"} {
		c := base
		c.ListenAddr = addr
		if err := c.Validate(); err != nil {
			t.Errorf("loopback %q: %v", addr, err)
		}
	}
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		for _, size := range []int64{320 << 10, 10 << 20} {
			c := base
			c.Region = "21vianet"
			c.NetDial.ChunkBytes = size
			c.NetDial.DoHURL = "https://dns.example/dns-query"
			c.NetDial.ProxyURL = scheme + "://localhost:8080"
			if err := c.Validate(); err != nil {
				t.Errorf("%s proxy, %d bytes: %v", scheme, size, err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"wildcard IPv4", func(c *Config) { c.ListenAddr = "0.0.0.0:80" }},
		{"wildcard IPv6", func(c *Config) { c.ListenAddr = "[::]:80" }},
		{"LAN", func(c *Config) { c.ListenAddr = "192.168.1.1:80" }},
		{"hostname", func(c *Config) { c.ListenAddr = "localhost.example:80" }},
		{"missing port", func(c *Config) { c.ListenAddr = "127.0.0.1" }},
		{"empty port", func(c *Config) { c.ListenAddr = "[::1]:" }},
		{"relative directory", func(c *Config) { c.DataDir = "data" }},
		{"provider", func(c *Config) { c.Provider = "other" }},
		{"region", func(c *Config) { c.Region = "unknown" }},
		{"zero chunk", func(c *Config) { c.NetDial.ChunkBytes = 0 }},
		{"negative chunk", func(c *Config) { c.NetDial.ChunkBytes = -ChunkAlignment }},
		{"unaligned chunk", func(c *Config) { c.NetDial.ChunkBytes = DefaultChunkBytes + 1 }},
		{"aligned over ceiling", func(c *Config) { c.NetDial.ChunkBytes = (10 << 20) + ChunkAlignment }},
		{"DoH scheme", func(c *Config) { c.NetDial.DoHURL = "http://dns.example/query" }},
		{"DoH userinfo", func(c *Config) { c.NetDial.DoHURL = "https://user@dns.example/query" }},
		{"DoH host", func(c *Config) { c.NetDial.DoHURL = "https:///query" }},
		{"DoH malformed", func(c *Config) { c.NetDial.DoHURL = "https://[invalid" }},
		{"proxy scheme", func(c *Config) { c.NetDial.ProxyURL = "ftp://proxy.example" }},
		{"proxy host", func(c *Config) { c.NetDial.ProxyURL = "socks5:///path" }},
		{"proxy malformed", func(c *Config) { c.NetDial.ProxyURL = "http://[invalid" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.change(&c)
			if err := c.Validate(); err == nil {
				t.Fatal("Validate accepted invalid config")
			}
		})
	}
}

func TestIsExcludedPackage(t *testing.T) {
	for _, pkg := range []string{"com.miui.passwords", "com.xiaomi.finddevice", "com.xiaomi.account"} {
		if !IsExcludedPackage(pkg) {
			t.Errorf("missing hard exclusion for %q", pkg)
		}
	}
	for _, pkg := range []string{"com.miui.gallery", "com.miui.notes", "com.xiaomi.account.example"} {
		if IsExcludedPackage(pkg) {
			t.Errorf("unexpected exclusion for %q", pkg)
		}
	}
}

func TestReadPrivateFile(t *testing.T) {
	const data = "sample"
	for _, name := range []string{"exact limit", "0644", "symlink", "hardlink", "oversized", "directory"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "private")
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			limit := int64(len(data))
			switch name {
			case "0644":
				// Set the exact mode even with a restrictive umask.
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(path, path+".link"); err != nil {
					t.Fatal(err)
				}
				path += ".link"
			case "hardlink":
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				limit--
			case "directory":
				path = dir
			}
			got, err := ReadPrivateFile(path, limit)
			if name == "exact limit" {
				if err != nil || string(got) != data {
					t.Fatalf("ReadPrivateFile = %q, %v; want %q, nil", got, err, data)
				}
			} else if err == nil || len(got) != 0 {
				t.Fatalf("expected rejection without data, got %q, %v", got, err)
			}
		})
	}
}

func TestWritePrivateFileAtomicReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "private")
	write := func(data string) os.FileInfo {
		t.Helper()
		if err := WritePrivateFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			t.Fatalf("expected regular 0600 file, got %v", info.Mode())
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != data {
			t.Fatalf("read back %q, %v; want %q, nil", got, err, data)
		}
		return info
	}

	before := write("old contents")
	// A reader opened before rename must not observe truncation or new bytes.
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	after := write("new")
	if os.SameFile(before, after) {
		t.Fatal("file was overwritten in place")
	}
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != "old contents" {
		t.Fatalf("existing reader got %q, %v", got, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected only the destination file, got %v, %v", entries, err)
	}
}

func TestLoad(t *testing.T) {
	const valid = `{"dataDir":"/data"}`
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"trailing whitespace", valid + " \n\t", true},
		{"unknown field", `{"dataDir":"/data","extra":true}`, false},
		{"unknown nested field", `{"dataDir":"/data","netDial":{"chunkByte":1}}`, false},
		{"trailing garbage", valid + " garbage", false},
		{"second object", valid + " {}", false},
		{"trailing null", valid + " null", false},
		{"validation", `{"dataDir":"relative"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := WritePrivateFile(path, []byte(tc.raw)); err != nil {
				t.Fatal(err)
			}
			got, err := Load(path)
			if !tc.valid {
				if err == nil {
					t.Fatal("Load accepted invalid input")
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, Default("/data")) {
				t.Fatalf("expected defaulted config, got %+v, %v", got, err)
			}
		})
	}
}

func TestGalleryStorageAnd21Vianet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := WritePrivateFile(path, []byte(`{"dataDir":"/data","region":"21vianet","gallery":{"driveId":"drv1","storageNamespace":"approot"}}`)); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil || cfg.Gallery.DriveID != "drv1" || cfg.Gallery.StorageNamespace != "approot" {
		t.Fatalf("gallery = %+v, err = %v", cfg.Gallery, err)
	}
	profile, err := RegionProfile(cfg.Region)
	if err != nil || profile.AuthBase != "https://login.chinacloudapi.cn" ||
		profile.GraphBase != "https://microsoftgraph.chinacloudapi.cn" ||
		profile.UploadHost != "sharepoint.cn" || profile.DownloadHost != "sharepoint.cn" {
		t.Fatalf("region = %+v, err = %v", profile, err)
	}
	for _, ns := range []string{"", "root", "approot", "other", "ROOT"} {
		cfg.Gallery.StorageNamespace = ns
		valid := ns == "" || ns == "root" || ns == "approot"
		if err := cfg.Validate(); (err == nil) != valid {
			t.Errorf("namespace %q: %v", ns, err)
		}
	}
}
