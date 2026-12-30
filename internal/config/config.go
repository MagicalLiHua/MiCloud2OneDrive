package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
)

const (
	DefaultListenAddr    = "127.0.0.1:16888"
	DefaultChunkBytes    = 5 << 20 // 5 MiB = 16 x 320 KiB
	ChunkAlignment       = 320 << 10
	MaxChunkBytes        = 10 << 20
	DefaultMaxFile       = 8 << 20
	HardMaxFile          = 16 << 30
	DefaultCacheMaxBytes = 200 << 20 // 200 MiB
	MaxCacheBytes        = 2 << 30   // 2 GiB
)

// ExcludedPackages are never hooked, scheduled, or proxied by m2od.
var ExcludedPackages = []string{
	"com.miui.passwords",
	"com.xiaomi.finddevice",
	"com.xiaomi.account",
}

func IsExcludedPackage(pkg string) bool {
	for _, p := range ExcludedPackages {
		if pkg == p {
			return true
		}
	}
	return false
}

type RegionConfig struct {
	Name         string `json:"name"`
	AuthBase     string `json:"authBase"`
	GraphBase    string `json:"graphBase"`
	UploadHost   string `json:"uploadHost"`
	DownloadHost string `json:"downloadHost"`
}

func RegionProfile(name string) (RegionConfig, error) {
	switch name {
	case "", "global":
		return RegionConfig{
			Name:         "global",
			AuthBase:     "https://login.microsoftonline.com",
			GraphBase:    "https://graph.microsoft.com",
			UploadHost:   "my.microsoftpersonalcontent.com",
			DownloadHost: "my.microsoftpersonalcontent.com",
		}, nil
	case "21vianet":
		return RegionConfig{
			Name:         "21vianet",
			AuthBase:     "https://login.chinacloudapi.cn",
			GraphBase:    "https://microsoftgraph.chinacloudapi.cn",
			UploadHost:   "sharepoint.cn",
			DownloadHost: "sharepoint.cn",
		}, nil
	default:
		return RegionConfig{}, fmt.Errorf("unsupported region: %q", name)
	}
}

type NetDialConfig struct {
	DoHURL              string              `json:"dohUrl,omitempty"`
	CandidateIPs        map[string][]string `json:"candidateIps,omitempty"`
	ProxyURL            string              `json:"proxyUrl,omitempty"`
	ChunkBytes          int64               `json:"chunkBytes,omitempty"`
	DownloadConcurrency int                 `json:"downloadConcurrency,omitempty"`
	ProbeTimeoutMs      int                 `json:"probeTimeoutMs,omitempty"`
	CacheMaxBytes       int64               `json:"cacheMaxBytes,omitempty"`
	DisableMediaCache   bool                `json:"disableMediaCache,omitempty"`
	DisableStateCache   bool                `json:"disableStateCache,omitempty"`
}

type WebDAVConfig struct {
	Endpoint   string `json:"endpoint,omitempty"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
	RootPath   string `json:"rootPath,omitempty"`
	QuotaBytes int64  `json:"quotaBytes,omitempty"`
}

type GalleryConfig struct {
	DriveID           string   `json:"driveId,omitempty"`
	StorageNamespace  string   `json:"storageNamespace,omitempty"` // "" and "root" use the drive root; "approot" uses the special app folder.
	Mode              string   `json:"mode,omitempty"`             // "off" | "steady"
	AllowChanges      bool     `json:"allowChanges,omitempty"`
	OwnerEdits        bool     `json:"ownerEdits,omitempty"`
	MaxFileBytes      int64    `json:"maxFileBytes,omitempty"`
	MaxItemsPerMinute int      `json:"maxItemsPerMinute,omitempty"`
	MaxBytesPerDay    int64    `json:"maxBytesPerDay,omitempty"`
	ExcludedAlbumIDs  []string `json:"excludedAlbumIds,omitempty"`
	AppFolderRoot     string   `json:"appFolderRoot,omitempty"`
}

type Config struct {
	ListenAddr string        `json:"listenAddr,omitempty"`
	DataDir    string        `json:"dataDir"`
	Provider   string        `json:"provider,omitempty"` // "onedrive" | "webdav"
	Region     string        `json:"region,omitempty"`   // "global" | "21vianet"
	NetDial    NetDialConfig `json:"netDial,omitempty"`
	Gallery    GalleryConfig `json:"gallery,omitempty"`
	WebDAV     WebDAVConfig  `json:"webdav,omitempty"`
}

func Default(dataDir string) Config {
	return Config{
		ListenAddr: DefaultListenAddr,
		DataDir:    dataDir,
		Provider:   "onedrive",
		Region:     "global",
		NetDial: NetDialConfig{
			ChunkBytes:          DefaultChunkBytes,
			DownloadConcurrency: 4,
			ProbeTimeoutMs:      2500,
			CacheMaxBytes:       DefaultCacheMaxBytes,
		},
		Gallery: GalleryConfig{
			Mode:              "off",
			AllowChanges:      false,
			MaxFileBytes:      DefaultMaxFile,
			MaxItemsPerMinute: 60,
			MaxBytesPerDay:    16 << 30,
			AppFolderRoot:     "MiCloud",
			StorageNamespace:  "root",
		},
	}
}

func (c *Config) ApplyDefaults() {
	if c.ListenAddr == "" {
		c.ListenAddr = DefaultListenAddr
	}
	if c.Provider == "" {
		c.Provider = "onedrive"
	}
	if c.Region == "" {
		c.Region = "global"
	}
	if c.NetDial.ChunkBytes == 0 {
		c.NetDial.ChunkBytes = DefaultChunkBytes
	}
	if c.NetDial.DownloadConcurrency == 0 {
		c.NetDial.DownloadConcurrency = 4
	}
	if c.NetDial.ProbeTimeoutMs == 0 {
		c.NetDial.ProbeTimeoutMs = 2500
	}
	if c.NetDial.CacheMaxBytes == 0 && !c.NetDial.DisableMediaCache {
		c.NetDial.CacheMaxBytes = DefaultCacheMaxBytes
	}
	if c.Gallery.Mode == "" {
		c.Gallery.Mode = "off"
	}
	if c.Gallery.MaxFileBytes == 0 {
		c.Gallery.MaxFileBytes = DefaultMaxFile
	}
	if c.Gallery.MaxItemsPerMinute == 0 {
		c.Gallery.MaxItemsPerMinute = 60
	}
	if c.Gallery.MaxBytesPerDay == 0 {
		c.Gallery.MaxBytesPerDay = 16 << 30
	}
	if c.Gallery.StorageNamespace == "" {
		c.Gallery.StorageNamespace = "root"
	}
	if c.Gallery.AppFolderRoot == "" {
		c.Gallery.AppFolderRoot = "MiCloud"
	}
}

func (c Config) Validate() error {
	if err := ValidateLoopbackAddr(c.ListenAddr); err != nil {
		return err
	}
	if c.DataDir == "" || !filepath.IsAbs(c.DataDir) {
		return errors.New("dataDir must be an absolute path")
	}
	if c.Provider != "onedrive" && c.Provider != "webdav" {
		return fmt.Errorf("unsupported provider: %q", c.Provider)
	}
	if c.Provider == "webdav" {
		if err := validateWebDAVConfig(c.WebDAV); err != nil {
			return err
		}
	}
	if _, err := RegionProfile(c.Region); err != nil {
		return err
	}
	if c.NetDial.ChunkBytes <= 0 || c.NetDial.ChunkBytes > MaxChunkBytes || c.NetDial.ChunkBytes%ChunkAlignment != 0 {
		return errors.New("netDial.chunkBytes must be a multiple of 320 KiB in (0, 10 MiB]")
	}
	if c.NetDial.DownloadConcurrency < 1 || c.NetDial.DownloadConcurrency > 8 {
		return errors.New("netDial.downloadConcurrency must be in [1, 8]")
	}
	if c.NetDial.ProbeTimeoutMs < 200 || c.NetDial.ProbeTimeoutMs > 30000 {
		return errors.New("netDial.probeTimeoutMs must be in [200, 30000]")
	}
	if c.NetDial.CacheMaxBytes < 0 || c.NetDial.CacheMaxBytes > MaxCacheBytes {
		return errors.New("netDial.cacheMaxBytes must be in [0, 2 GiB]")
	}
	if c.NetDial.DoHURL != "" {
		u, err := url.Parse(c.NetDial.DoHURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return errors.New("netDial.dohUrl must be an https URL without credentials")
		}
	}
	if c.NetDial.ProxyURL != "" {
		u, err := url.Parse(c.NetDial.ProxyURL)
		if err != nil || !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "socks5") && !strings.EqualFold(u.Scheme, "socks5h") || u.Host == "" {
			return errors.New("netDial.proxyUrl must be http, https, socks5, or socks5h")
		}
	}
	switch c.Gallery.StorageNamespace {
	case "", "root", "approot":
	default:
		return fmt.Errorf("unsupported gallery.storageNamespace: %q", c.Gallery.StorageNamespace)
	}
	if c.Gallery.Mode != "off" && c.Gallery.Mode != "steady" {
		return fmt.Errorf("unsupported gallery.mode: %q", c.Gallery.Mode)
	}
	if c.Gallery.MaxFileBytes <= 0 || c.Gallery.MaxFileBytes > HardMaxFile {
		return errors.New("gallery.maxFileBytes out of range")
	}
	if c.Gallery.MaxItemsPerMinute < 1 || c.Gallery.MaxItemsPerMinute > 600 {
		return errors.New("gallery.maxItemsPerMinute out of range")
	}
	if c.Gallery.MaxBytesPerDay < 1 {
		return errors.New("gallery.maxBytesPerDay must be positive")
	}
	if strings.ContainsAny(c.Gallery.AppFolderRoot, "\\\x00") || strings.HasPrefix(c.Gallery.AppFolderRoot, "/") {
		return errors.New("invalid gallery.appFolderRoot")
	}
	return nil
}

func validateWebDAVConfig(w WebDAVConfig) error {
	endpoint := strings.TrimSpace(w.Endpoint)
	if endpoint == "" || strings.Contains(endpoint, "#") {
		return errors.New("webdav.endpoint must be a non-empty https or loopback http URL without fragment")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Fragment != "" {
		return errors.New("webdav.endpoint must be a valid https or loopback http URL without fragment")
	}
	switch {
	case strings.EqualFold(u.Scheme, "https"):
	case strings.EqualFold(u.Scheme, "http") && isLoopbackHost(u.Hostname()):
	default:
		return errors.New("webdav.endpoint must use https or loopback http")
	}
	if strings.Contains(w.RootPath, "..") || strings.ContainsAny(w.RootPath, "\\#?") {
		return errors.New("invalid webdav.rootPath")
	}
	for _, r := range w.RootPath {
		if unicode.IsControl(r) {
			return errors.New("invalid webdav.rootPath")
		}
	}
	if w.QuotaBytes < 0 {
		return errors.New("webdav.quotaBytes must be non-negative")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func ValidateLoopbackAddr(addr string) error {
	host, portStr, err := splitHostPort(addr)
	if err != nil {
		return err
	}
	if portStr == "" {
		return errors.New("listenAddr missing port")
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("listenAddr must be loopback, got %q", host)
	}
	return nil
}

func splitHostPort(addr string) (string, string, error) {
	if strings.HasPrefix(addr, "[") {
		end := strings.IndexByte(addr, ']')
		if end < 0 || end+1 >= len(addr) || addr[end+1] != ':' {
			return "", "", errors.New("invalid bracketed listenAddr")
		}
		return addr[1:end], addr[end+2:], nil
	}
	i := strings.LastIndexByte(addr, ':')
	if i < 0 {
		return "", "", errors.New("invalid listenAddr")
	}
	return addr[:i], addr[i+1:], nil
}

// ReadPrivateFile opens a regular 0600 file owned by the current uid with
// O_NOFOLLOW and single hard link, bounded by maxBytes.
func ReadPrivateFile(path string, maxBytes int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return nil, errors.New("not a regular file")
	}
	if st.Nlink != 1 {
		return nil, errors.New("hardlinked file rejected")
	}
	if int(st.Uid) != os.Getuid() {
		return nil, errors.New("unexpected file owner")
	}
	if st.Mode&0o777 != 0o600 {
		return nil, errors.New("file permissions must be 0600")
	}
	if st.Size > maxBytes {
		return nil, errors.New("file exceeds size limit")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, errors.New("file grew past size limit")
	}
	return raw, nil
}

// WritePrivateFile writes atomically with 0600 permissions, file fsync, rename,
// and parent directory fsync.
func WritePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	dirFd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err == nil {
		_ = syscall.Fsync(dirFd)
		_ = syscall.Close(dirFd)
	}
	return nil
}

func Load(path string) (Config, error) {
	raw, err := ReadPrivateFile(path, 64<<10)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Config{}, errors.New("trailing data in config")
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
