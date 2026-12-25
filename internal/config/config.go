// Package config reads LocalTube's settings.
//
// Every setting can come from (later wins): its default, a config file, an environment
// variable LOCALTUBE_<NAME> and, for the most common ones, a command-line flag.
//
// The config file is plain "name = value" lines ("#" starts a comment). Names may be written
// as in the environment (LOCALTUBE_MAX_UPLOAD_GB) or short (max_upload_gb). It is read from
// -config / LOCALTUBE_CONFIG, or from localtube.conf in the current folder or the data folder.
package config

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Config holds all settings.
type Config struct {
	Name         string // site name shown in the header
	Addr         string // listen address, e.g. ":8090"
	HTTPSAddr    string // second address with HTTPS, needed to broadcast from phones ("" = off)
	BasePath     string // URL prefix behind a reverse proxy, e.g. "/localtube/" (default "/")
	HTTPRedirect bool   // port 80 leads to HTTPSAddr
	LocalName    string // name on the home network: "localtube" = localtube.local ("" = off)
	DataDir      string // database, logs, cache and, by default, media
	MediaDir     string // originals/, web/, thumbs/, .incoming/

	FFmpeg       string
	FFprobe      string
	Encoder      string // auto (Intel Quick Sync when available) | qsv | libx264
	X264Preset   string
	MaxShortSide int // shorter side of the browser copy, in pixels
	MaxFPS       int
	CRF          int
	QSVQuality   int // Quick Sync global_quality; 0 = CRF + 3
	AudioBitrate string

	ChunkSize      int64 // browser upload part size
	MaxUploadBytes int64 // 0 = no limit
	ReserveBytes   int64 // disk space that must remain free
	StaleUploads   time.Duration

	ShortcutEnabled bool   // iOS Shortcut endpoint (PUT /api/shortcut)
	ShortcutKey     string // generated on first run if empty

	LANOnly      bool     // accept only local network Host names
	AllowedHosts []string // extra Host names to accept
	PublicURL    string   // address shown for phones (when it can't be detected, e.g. Docker)
	Username     string   // optional HTTP Basic auth
	Password     string
	Signup       string // open: anyone on the network can create a channel | admin: only admins create them
	GuestAccess  bool   // visitors who are not signed in can watch

	Language string // auto (browser) or a fixed language code (en, pt-BR)
	Timezone *time.Location
	PageSize int

	Dev bool // read templates and static files from ./web on every request

	Move       bool     // import: move files instead of copying
	Channel    string   // import: @handle of the channel that receives the videos
	Args       []string // arguments left after the flags (e.g. the import path)
	ConfigFile string   // config file that was read, if any
}

// VideoExtensions are the file extensions accepted as video.
var VideoExtensions = []string{"mov", "mp4", "m4v", "mkv", "webm", "avi", "3gp", "mts", "m2ts", "wmv", "mpg", "mpeg"}

type option struct {
	name string // short name, also the env suffix (upper case) and the flag name (with dashes)
	def  string
	help string
	flag bool // also a command-line flag
	set  func(c *Config, v string) error
}

func str(dst func(*Config) *string) func(*Config, string) error {
	return func(c *Config, v string) error { *dst(c) = strings.TrimSpace(v); return nil }
}

func integer(dst func(*Config) *int) func(*Config, string) error {
	return func(c *Config, v string) error {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("not a number: %q", v)
		}
		*dst(c) = n
		return nil
	}
}

func boolean(dst func(*Config) *bool) func(*Config, string) error {
	return func(c *Config, v string) error {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("not true/false: %q", v)
		}
		*dst(c) = b
		return nil
	}
}

// size parses a number with an optional unit (KB, MB, GB, TB); unit is the default unit.
func size(dst func(*Config) *int64, unit int64) func(*Config, string) error {
	return func(c *Config, v string) error {
		v = strings.ToUpper(strings.TrimSpace(v))
		mult := unit
		for _, u := range []struct {
			s string
			m int64
		}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}} {
			if strings.HasSuffix(v, u.s) {
				v, mult = strings.TrimSpace(strings.TrimSuffix(v, u.s)), u.m
				break
			}
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 {
			return fmt.Errorf("not a size: %q", v)
		}
		*dst(c) = int64(f * float64(mult))
		return nil
	}
}

var localNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

var options = []option{
	{"addr", ":8090", "listen address (host:port)", true, str(func(c *Config) *string { return &c.Addr })},
	{"https_addr", ":8443", "second address, with HTTPS: phones only allow the camera (live broadcasts) on secure pages (off = disabled)", true, func(c *Config, v string) error {
		if v = strings.TrimSpace(v); strings.EqualFold(v, "off") {
			v = ""
		}
		c.HTTPSAddr = v
		return nil
	}},
	{"http_redirect", "false", "also answer on port 80 of the home network addresses, leading to the HTTPS address, so that typing just localtube.local works", false, boolean(func(c *Config) *bool { return &c.HTTPRedirect })},
	{"local_name", "localtube", "name announced on the home network, so the address never changes: localtube = localtube.local (off = disabled)", false, func(c *Config, v string) error {
		v = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v)), ".local")
		if v == "off" {
			v = ""
		}
		if v != "" && !localNameRe.MatchString(v) {
			return fmt.Errorf("use only letters, digits and dashes: %q", v)
		}
		c.LocalName = v
		return nil
	}},
	{"data", "data", "data folder: database, logs, cache and, by default, videos", true, str(func(c *Config) *string { return &c.DataDir })},
	{"media", "", "videos folder (default <data>/media)", true, str(func(c *Config) *string { return &c.MediaDir })},
	{"base_path", "/", "URL prefix when served behind a reverse proxy, e.g. /localtube/", true, str(func(c *Config) *string { return &c.BasePath })},
	{"name", "LocalTube", "site name", false, str(func(c *Config) *string { return &c.Name })},
	{"lang", "auto", "interface language: auto (from the browser), en or pt-BR", true, str(func(c *Config) *string { return &c.Language })},
	{"tz", "", "time zone for dates, e.g. America/New_York (default: system or TZ)", false, func(c *Config, v string) error {
		v = strings.TrimSpace(v)
		if v == "" {
			v = os.Getenv("TZ")
		}
		if v == "" {
			c.Timezone = time.Local
			return nil
		}
		loc, err := time.LoadLocation(v)
		if err != nil {
			return fmt.Errorf("unknown time zone %q", v)
		}
		c.Timezone = loc
		return nil
	}},

	{"ffmpeg", "ffmpeg", "FFmpeg executable (name in PATH or full path)", true, str(func(c *Config) *string { return &c.FFmpeg })},
	{"ffprobe", "ffprobe", "FFprobe executable (name in PATH or full path)", true, str(func(c *Config) *string { return &c.FFprobe })},
	{"encoder", "auto", "auto (Intel Quick Sync when available), qsv or libx264 (CPU only)", true, str(func(c *Config) *string { return &c.Encoder })},
	{"max_short_side", "1080", "shorter side of the browser copy, in pixels", false, integer(func(c *Config) *int { return &c.MaxShortSide })},
	{"max_fps", "60", "maximum frame rate of the browser copy", false, integer(func(c *Config) *int { return &c.MaxFPS })},
	{"crf", "22", "libx264 quality (lower = better and bigger)", false, integer(func(c *Config) *int { return &c.CRF })},
	{"qsv_quality", "0", "Quick Sync quality (global_quality); 0 = crf + 3", false, integer(func(c *Config) *int { return &c.QSVQuality })},
	{"x264_preset", "veryfast", "libx264 preset (ultrafast ... veryslow)", false, str(func(c *Config) *string { return &c.X264Preset })},
	{"audio_bitrate", "160k", "AAC audio bitrate of the browser copy", false, str(func(c *Config) *string { return &c.AudioBitrate })},

	{"chunk_mb", "8", "browser upload part size, in MB", false, size(func(c *Config) *int64 { return &c.ChunkSize }, 1<<20)},
	{"max_upload_gb", "0", "largest accepted video, in GB (0 = no limit)", false, size(func(c *Config) *int64 { return &c.MaxUploadBytes }, 1<<30)},
	{"reserve_gb", "5", "disk space that must remain free, in GB", false, size(func(c *Config) *int64 { return &c.ReserveBytes }, 1<<30)},
	{"stale_upload_days", "7", "unfinished uploads are deleted after this many days", false, func(c *Config, v string) error {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return fmt.Errorf("not a number of days: %q", v)
		}
		c.StaleUploads = time.Duration(n) * 24 * time.Hour
		return nil
	}},
	{"page_size", "48", "videos per page on the home page", false, integer(func(c *Config) *int { return &c.PageSize })},

	{"shortcut", "true", "enable the iOS Shortcut upload endpoint", false, boolean(func(c *Config) *bool { return &c.ShortcutEnabled })},
	{"shortcut_key", "", "shared iOS Shortcut key from before channels (each channel has its own key; videos sent with this one go to the first administrator)", false, str(func(c *Config) *string { return &c.ShortcutKey })},
	{"lan_only", "true", "answer only to local network host names (localhost, private IPs, .local)", false, boolean(func(c *Config) *bool { return &c.LANOnly })},
	{"allowed_hosts", "", "extra host names to accept, comma separated", false, func(c *Config, v string) error {
		c.AllowedHosts = nil
		for _, h := range strings.Split(v, ",") {
			if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
				c.AllowedHosts = append(c.AllowedHosts, h)
			}
		}
		return nil
	}},
	{"public_url", "", "address shown for phones, e.g. http://192.168.0.10:8090 (default: detected)", false, func(c *Config, v string) error {
		c.PublicURL = strings.TrimRight(strings.TrimSpace(v), "/")
		return nil
	}},
	{"username", "", "HTTP Basic auth user (default localtube when a password is set)", false, str(func(c *Config) *string { return &c.Username })},
	{"password", "", "HTTP Basic auth password; empty = no login", false, str(func(c *Config) *string { return &c.Password })},
	{"signup", "open", "who creates channels: open (anyone on the network) or admin (only administrators)", false, func(c *Config, v string) error {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "open" && v != "admin" {
			return fmt.Errorf("must be open or admin: %q", v)
		}
		c.Signup = v
		return nil
	}},
	{"guest_access", "true", "visitors who are not signed in can watch (false = sign in to watch)", false, boolean(func(c *Config) *bool { return &c.GuestAccess })},
	{"dev", "false", "development: read templates and static files from ./web", true, boolean(func(c *Config) *bool { return &c.Dev })},
}

// Parse reads the settings for command name from defaults, config file, environment and args.
func Parse(name string, args []string) (*Config, error) {
	c := &Config{}
	for _, o := range options {
		if err := o.set(c, o.def); err != nil {
			return nil, fmt.Errorf("default %s: %w", o.name, err)
		}
	}

	// Flags are read first only to learn -config and -data; their values are applied last.
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	flagVals := map[string]string{}
	var configPath string
	fs.StringVar(&configPath, "config", "", "config file")
	for _, o := range options {
		if !o.flag {
			continue
		}
		o := o
		fname := strings.ReplaceAll(o.name, "_", "-")
		if o.def == "true" || o.def == "false" {
			fs.BoolFunc(fname, o.help, func(v string) error { flagVals[o.name] = v; return nil })
		} else {
			fs.Func(fname, o.help, func(v string) error { flagVals[o.name] = v; return nil })
		}
	}
	if name == "import" {
		fs.BoolVar(&c.Move, "move", false, "move the files instead of copying")
		fs.StringVar(&c.Channel, "channel", "", "@handle of the channel that receives the videos (default: the first administrator)")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(os.Stdout, name, fs)
		}
		return nil, err
	}
	c.Args = fs.Args()

	if configPath == "" {
		configPath = os.Getenv("LOCALTUBE_CONFIG")
	}
	if configPath == "" {
		dataDir := firstNonEmpty(flagVals["data"], os.Getenv("LOCALTUBE_DATA"), "data")
		for _, p := range []string{"localtube.conf", filepath.Join(dataDir, "localtube.conf")} {
			if _, err := os.Stat(p); err == nil {
				configPath = p
				break
			}
		}
	}
	if configPath != "" {
		if err := c.readFile(configPath); err != nil {
			return nil, err
		}
		c.ConfigFile = configPath
	}

	for _, o := range options {
		env := "LOCALTUBE_" + strings.ToUpper(o.name)
		if v, ok := os.LookupEnv(env); ok && v != "" {
			if err := o.set(c, v); err != nil {
				return nil, fmt.Errorf("%s: %w", env, err)
			}
		}
	}

	for _, o := range options {
		if v, ok := flagVals[o.name]; ok {
			if err := o.set(c, v); err != nil {
				return nil, fmt.Errorf("-%s: %w", strings.ReplaceAll(o.name, "_", "-"), err)
			}
		}
	}
	return c, c.finish()
}

func (c *Config) readFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("config file: %w", err)
	}
	defer f.Close()
	byName := map[string]option{}
	for _, o := range options {
		byName[o.name] = o
	}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		k, v, ok := strings.Cut(text, "=")
		if !ok {
			return fmt.Errorf("%s:%d: expected name = value", path, line)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		k = strings.TrimPrefix(strings.ReplaceAll(k, "-", "_"), "localtube_")
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		o, ok := byName[k]
		if !ok {
			return fmt.Errorf("%s:%d: unknown setting %q", path, line, k)
		}
		if err := o.set(c, v); err != nil {
			return fmt.Errorf("%s:%d: %s: %w", path, line, k, err)
		}
	}
	return sc.Err()
}

func (c *Config) finish() error {
	c.BasePath = "/" + strings.Trim(c.BasePath, "/") + "/"
	if c.BasePath == "//" {
		c.BasePath = "/"
	}
	var err error
	if c.DataDir, err = filepath.Abs(c.DataDir); err != nil {
		return err
	}
	if c.MediaDir == "" {
		c.MediaDir = filepath.Join(c.DataDir, "media")
	}
	if c.MediaDir, err = filepath.Abs(c.MediaDir); err != nil {
		return err
	}
	if c.Password != "" && c.Username == "" {
		c.Username = "localtube"
	}
	if c.QSVQuality <= 0 {
		c.QSVQuality = c.CRF + 3
	}
	switch {
	case c.MaxShortSide < 144:
		return errors.New("max_short_side must be at least 144")
	case c.MaxFPS < 1:
		return errors.New("max_fps must be at least 1")
	case c.ChunkSize < 1<<20:
		return errors.New("chunk_mb must be at least 1")
	case c.PageSize < 1:
		return errors.New("page_size must be at least 1")
	}
	return nil
}

// DBPath is the SQLite database.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "localtube.db") }

// CacheDir holds generated files (e.g. color LUTs).
func (c *Config) CacheDir() string { return filepath.Join(c.DataDir, "cache") }

// TLSDir holds the local certificate authority of the HTTPS address.
func (c *Config) TLSDir() string { return filepath.Join(c.DataDir, "tls") }

// LogDir holds the log and the FFmpeg logs of failed conversions.
func (c *Config) LogDir() string { return filepath.Join(c.DataDir, "logs") }

// Example writes a commented config file with every setting and its default.
func Example(w io.Writer) {
	fmt.Fprintln(w, "# LocalTube configuration: \"name = value\" lines, # starts a comment.")
	fmt.Fprintln(w, "# Every setting can also be set with an environment variable LOCALTUBE_<NAME>,")
	fmt.Fprintln(w, "# e.g. LOCALTUBE_MAX_UPLOAD_GB=20. Remove the # in front of the lines you change.")
	fmt.Fprintln(w)
	for _, o := range options {
		fmt.Fprintf(w, "# %s\n%s\n\n", o.help, strings.TrimSpace("#"+o.name+" = "+o.def))
	}
}

func printUsage(w io.Writer, name string, fs *flag.FlagSet) {
	fmt.Fprintf(w, "Usage: localtube %s [options]\n\nOptions:\n", name)
	var names []string
	fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  -%-12s %s\n", n, fs.Lookup(n).Usage)
	}
	fmt.Fprintln(w, "\nEvery setting (and its LOCALTUBE_* variable): localtube config")
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
