// Package config loads and validates /etc/dioskuri/config.toml.
package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the whole configuration file.
type Config struct {
	Server        Server          `toml:"server"`
	Web           Web             `toml:"web"`
	Mail          Mail            `toml:"mail"`
	Schedule      Schedule        `toml:"schedule"`
	Retention     Retention       `toml:"retention"`
	Check         Check           `toml:"check"`
	SSH           SSH             `toml:"ssh"`
	Hosts         []Host          `toml:"host"`
	Files         []Files         `toml:"files"`
	LibvirtVMs    []LibvirtVM     `toml:"libvirt_vm"`
	HomeAssistant []HomeAssistant `toml:"homeassistant"`
	UniFi         []UniFi         `toml:"unifi"`
	GDrives       []GDrive        `toml:"gdrive"`
	Reminders     []Reminder      `toml:"reminder"`
}

// Server describes the machine Dioskuri runs on.
type Server struct {
	// Host is the snapshot host for data from the server itself. Without it
	// the agent uses the system host name at the start of each run, which can
	// still be "localhost" early after boot.
	Host string `toml:"host"`
}

type Web struct {
	Listen  string `toml:"listen"`
	BaseURL string `toml:"base_url"`
	// AllowedHosts limits accepted Host headers to defend against DNS
	// rebinding. Empty allows any host.
	AllowedHosts []string `toml:"allowed_hosts"`
}

type Mail struct {
	To   string `toml:"to"`
	From string `toml:"from"`
}

type Schedule struct {
	DueDay     int `toml:"due_day"`
	RepeatDays int `toml:"repeat_days"`
}

type Retention struct {
	KeepMonthly int `toml:"keep_monthly"`
	KeepYearly  int `toml:"keep_yearly"`
}

type Check struct {
	ReadDataSubset string `toml:"read_data_subset"`
}

// SSH holds the identity the agent uses for every remote host.
type SSH struct {
	Key        string `toml:"key"`
	KnownHosts string `toml:"known_hosts"`
}

// Host is a remote machine reached over SSH. Its commands are written out in
// full, including sudo where needed; Dioskuri only appends arguments and never
// adds privileges on its own.
type Host struct {
	Name    string `toml:"name"`
	SSH     string `toml:"ssh"`
	SSHPort int    `toml:"ssh_port"`
	// SSHKey overrides [ssh] key for this host.
	SSHKey string `toml:"ssh_key"`
	// SFTPServer is the command sshfs runs as its SFTP server, for example
	// "/usr/bin/sudo -n /usr/libexec/ssh/sftp-server". Empty uses the SFTP
	// subsystem as the SSH user.
	SFTPServer string `toml:"sftp_server"`
	// Virsh and Rm are used by libvirt_vm modules on this host.
	Virsh string `toml:"virsh"`
	Rm    string `toml:"rm"`
}

// GDrive backs up a Google Drive folder through an rclone remote.
type GDrive struct {
	Name string `toml:"name"`
	// Remote is the rclone remote in /etc/dioskuri/creds/rclone.conf.
	Remote string `toml:"remote"`
	// Folder is the path below the Drive root; empty is the whole Drive.
	Folder string `toml:"folder"`
	// TakeoutFolder marks a folder Google Takeout exports to. Its .zip and
	// .tgz archives are extracted and their contents backed up, so restic can
	// deduplicate between exports, and then deleted permanently; other files
	// are skipped. Otherwise the folder is backed up as it is and nothing is
	// extracted or deleted.
	TakeoutFolder bool `toml:"takeout_folder"`
}

// Reminder mails a fixed message every year on Month/Day, or every month on
// Day when Month is 0.
type Reminder struct {
	Name    string `toml:"name"`
	Month   int    `toml:"month"`
	Day     int    `toml:"day"`
	Subject string `toml:"subject"`
	Body    string `toml:"body"`
}

// Files backs up paths from the server, a host over sshfs, or an SMB share.
type Files struct {
	Name     string   `toml:"name"`
	Host     string   `toml:"host"`
	SMB      string   `toml:"smb"`
	Creds    string   `toml:"creds"`
	SMBVers  string   `toml:"smb_version"`
	Paths    []string `toml:"paths"`
	Excludes []string `toml:"excludes"`
	WakeMAC  string   `toml:"wake_mac"`
	WakeWait Duration `toml:"wake_wait"`
	// Compression enables SSH compression for hosts. Off by default: it slows
	// weak CPUs down and most file data is already compressed.
	Compression *bool `toml:"compression"`
}

// Transport is how a Files target is reached.
type Transport string

const (
	Local   Transport = "local"
	OverSSH Transport = "ssh"
	OverSMB Transport = "smb"
)

// UseCompression reports whether sshfs should compress; default off.
func (f Files) UseCompression() bool { return f.Compression != nil && *f.Compression }

func (f Files) Transport() Transport {
	switch {
	case f.Host != "":
		return OverSSH
	case f.SMB != "":
		return OverSMB
	default:
		return Local
	}
}

// Fallback is what a libvirt_vm module does when a running guest cannot be
// quiesced through the guest agent.
type Fallback string

const (
	FallbackNone            Fallback = "none"
	FallbackShutdown        Fallback = "shutdown"
	FallbackCrashConsistent Fallback = "crash-consistent"
)

// LibvirtVM backs up one libvirt domain on the server or a host.
type LibvirtVM struct {
	Name            string   `toml:"name"`
	Domain          string   `toml:"domain"`
	Host            string   `toml:"host"`
	Fallback        Fallback `toml:"fallback"`
	ShutdownTimeout Duration `toml:"shutdown_timeout"`
	// Compression enables SSH compression for remote VMs. On by default:
	// thin and preallocated images contain long runs of zeros.
	Compression *bool `toml:"compression"`
}

// UseCompression reports whether sshfs should compress; default on.
func (v LibvirtVM) UseCompression() bool { return v.Compression == nil || *v.Compression }

// HomeAssistant creates a full backup on Home Assistant OS through the SSH
// add-on and stores it.
type HomeAssistant struct {
	Name string `toml:"name"`
	Host string `toml:"host"`
}

// UniFi downloads the UniFi Network app backup (.unf) through the console's
// HTTPS API. The console has a self-signed certificate, so its public key is
// pinned instead.
type UniFi struct {
	Name string `toml:"name"`
	URL  string `toml:"url"`
	// Creds is a root-only file with "username=" and "password=" lines, the
	// same format as SMB credentials.
	Creds string `toml:"creds"`
	// PublicKeySHA256 is the hex SHA-256 of the certificate's public key
	// (SubjectPublicKeyInfo); colons are ignored.
	PublicKeySHA256 string `toml:"public_key_sha256"`
	Site            string `toml:"site"`
}

// Pin returns the normalized public key pin.
func (u UniFi) Pin() string {
	return strings.ToLower(strings.ReplaceAll(u.PublicKeySHA256, ":", ""))
}

// HostByName returns the host with the given name.
func (c *Config) HostByName(name string) (Host, bool) {
	for _, h := range c.Hosts {
		if h.Name == name {
			return h, true
		}
	}
	return Host{}, false
}

// Duration parses TOML strings like "5m".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// ModuleRef names one configured module and its type.
type ModuleRef struct {
	Name string
	Type string
}

// Modules lists configured modules in run order.
func (c *Config) Modules() []ModuleRef {
	var refs []ModuleRef
	for _, f := range c.Files {
		refs = append(refs, ModuleRef{f.Name, "files"})
	}
	for _, v := range c.LibvirtVMs {
		refs = append(refs, ModuleRef{v.Name, "libvirt_vm"})
	}
	for _, h := range c.HomeAssistant {
		refs = append(refs, ModuleRef{h.Name, "homeassistant"})
	}
	for _, u := range c.UniFi {
		refs = append(refs, ModuleRef{u.Name, "unifi"})
	}
	for _, g := range c.GDrives {
		refs = append(refs, ModuleRef{g.Name, "gdrive"})
	}
	return refs
}

// Load reads and validates a configuration file.
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}

// Parse decodes configuration from a string; used in tests.
func Parse(s string) (*Config, error) {
	var c Config
	md, err := toml.Decode(s, &c)
	if err != nil {
		return nil, err
	}
	if len(md.Undecoded()) > 0 {
		return nil, fmt.Errorf("unknown keys: %v", md.Undecoded())
	}
	c.applyDefaults()
	return &c, c.Validate()
}

func (c *Config) applyDefaults() {
	if c.Web.Listen == "" {
		c.Web.Listen = ":8460"
	}
	if c.Mail.To == "" {
		c.Mail.To = "root"
	}
	if c.Mail.From == "" {
		c.Mail.From = "dioskuri"
	}
	if c.Schedule.DueDay == 0 {
		c.Schedule.DueDay = 15
	}
	if c.Schedule.RepeatDays == 0 {
		c.Schedule.RepeatDays = 3
	}
	if c.Retention.KeepMonthly == 0 && c.Retention.KeepYearly == 0 {
		c.Retention.KeepMonthly = 12
		c.Retention.KeepYearly = 5
	}
	if c.Check.ReadDataSubset == "" {
		c.Check.ReadDataSubset = "5%"
	}
	if c.SSH.Key == "" {
		c.SSH.Key = "/etc/dioskuri/creds/id_ed25519"
	}
	if c.SSH.KnownHosts == "" {
		c.SSH.KnownHosts = "/etc/dioskuri/creds/known_hosts"
	}
	for i := range c.Hosts {
		h := &c.Hosts[i]
		if h.SSHPort == 0 {
			h.SSHPort = 22
		}
		if h.Virsh == "" {
			h.Virsh = "/usr/bin/virsh"
		}
		if h.Rm == "" {
			h.Rm = "/usr/bin/rm"
		}
	}
	for i := range c.Files {
		f := &c.Files[i]
		if f.SMBVers == "" {
			f.SMBVers = "3.1.1"
		}
		if f.WakeWait.Duration == 0 {
			f.WakeWait.Duration = 3 * time.Minute
		}
	}
	for i := range c.UniFi {
		if c.UniFi[i].Site == "" {
			c.UniFi[i].Site = "default"
		}
	}
	for i := range c.LibvirtVMs {
		v := &c.LibvirtVMs[i]
		if v.Domain == "" {
			v.Domain = v.Name
		}
		if v.Fallback == "" {
			v.Fallback = FallbackNone
		}
		if v.ShutdownTimeout.Duration == 0 {
			v.ShutdownTimeout.Duration = 5 * time.Minute
		}
	}
}

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	sshRe    = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+$`)
	smbRe    = regexp.MustCompile(`^//[A-Za-z0-9.-]+/[^/\\]+$`)
	macRe    = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)
	subsetRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?%$|^[0-9]+/[0-9]+$`)
)

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	var errs []error
	if h := c.Server.Host; h != "" && (!nameRe.MatchString(h) || h == "localhost") {
		errs = append(errs, fmt.Errorf("server: host %q must be lowercase letters, digits, and dashes, and not localhost", h))
	}
	// Capped at 28 so every month has the day.
	if c.Schedule.DueDay < 1 || c.Schedule.DueDay > 28 {
		errs = append(errs, errors.New("schedule: due_day must be between 1 and 28"))
	}
	if c.Schedule.RepeatDays < 1 {
		errs = append(errs, errors.New("schedule: repeat_days must be positive"))
	}
	if c.Retention.KeepMonthly < 0 || c.Retention.KeepYearly < 0 {
		errs = append(errs, errors.New("retention: values must not be negative"))
	}
	if !subsetRe.MatchString(c.Check.ReadDataSubset) {
		errs = append(errs, fmt.Errorf("check: read_data_subset %q must look like 5%% or 1/20", c.Check.ReadDataSubset))
	}
	seen := map[string]bool{}
	checkName := func(kind, name string) {
		if !nameRe.MatchString(name) {
			errs = append(errs, fmt.Errorf("%s: name %q must be lowercase letters, digits, and dashes", kind, name))
		}
		if seen[name] {
			errs = append(errs, fmt.Errorf("%s: duplicate module name %q", kind, name))
		}
		seen[name] = true
	}
	errs = append(errs, c.validateHosts()...)
	hostRef := func(kind, module, host string, required bool) {
		if host == "" {
			if required {
				errs = append(errs, fmt.Errorf("%s %s: host is required", kind, module))
			}
			return
		}
		if _, ok := c.HostByName(host); !ok {
			errs = append(errs, fmt.Errorf("%s %s: unknown host %q", kind, module, host))
		}
	}
	for _, f := range c.Files {
		checkName("files", f.Name)
		errs = append(errs, validateFiles(f)...)
		hostRef("files", f.Name, f.Host, false)
	}
	for _, h := range c.HomeAssistant {
		checkName("homeassistant", h.Name)
		hostRef("homeassistant", h.Name, h.Host, true)
	}
	for _, u := range c.UniFi {
		checkName("unifi", u.Name)
		errs = append(errs, validateUniFi(u)...)
	}
	for _, v := range c.LibvirtVMs {
		checkName("libvirt_vm", v.Name)
		hostRef("libvirt_vm", v.Name, v.Host, false)
		switch v.Fallback {
		case FallbackNone, FallbackShutdown, FallbackCrashConsistent:
		default:
			errs = append(errs, fmt.Errorf("libvirt_vm %s: fallback must be none, shutdown, or crash-consistent", v.Name))
		}
	}
	for _, g := range c.GDrives {
		checkName("gdrive", g.Name)
		errs = append(errs, validateGDrive(g)...)
	}
	errs = append(errs, c.validateReminders()...)
	return errors.Join(errs...)
}

// rcloneRemoteRe allows rclone remote names without spaces, which would need
// quoting elsewhere.
var rcloneRemoteRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func validateGDrive(g GDrive) []error {
	var errs []error
	if !rcloneRemoteRe.MatchString(g.Remote) {
		errs = append(errs, fmt.Errorf("gdrive %s: remote %q must be an rclone remote name (letters, digits, _ . -)", g.Name, g.Remote))
	}
	if strings.HasPrefix(g.Folder, "/") || strings.HasPrefix(g.Folder, "-") || strings.Contains(g.Folder, "..") || strings.Contains(g.Folder, ":") {
		errs = append(errs, fmt.Errorf("gdrive %s: folder %q must be a relative path without .. or :", g.Name, g.Folder))
	}
	if g.TakeoutFolder && strings.Trim(g.Folder, "/") == "" {
		errs = append(errs, fmt.Errorf("gdrive %s: takeout_folder needs a folder, not the whole Drive", g.Name))
	}
	return errs
}

func (c *Config) validateReminders() []error {
	var errs []error
	seen := map[string]bool{}
	for _, r := range c.Reminders {
		if !nameRe.MatchString(r.Name) {
			errs = append(errs, fmt.Errorf("reminder: name %q must be lowercase letters, digits, and dashes", r.Name))
		}
		if seen[r.Name] {
			errs = append(errs, fmt.Errorf("reminder: duplicate name %q", r.Name))
		}
		seen[r.Name] = true
		if err := validateReminderDate(r.Month, r.Day); err != nil {
			errs = append(errs, fmt.Errorf("reminder %s: %w", r.Name, err))
		}
		if strings.TrimSpace(r.Subject) == "" {
			errs = append(errs, fmt.Errorf("reminder %s: subject is required", r.Name))
		}
	}
	return errs
}

// validateReminderDate accepts a day that exists every year (no February 29),
// or every month (1-28) when month is 0.
func validateReminderDate(month, day int) error {
	switch {
	case month == 0:
		if day < 1 || day > 28 {
			return errors.New("day must be between 1 and 28 for a monthly reminder")
		}
	case month < 1 || month > 12:
		return errors.New("month must be between 1 and 12")
	default:
		// 2001 is not a leap year; time.Date normalizes nonexistent days.
		if t := time.Date(2001, time.Month(month), day, 0, 0, 0, 0, time.UTC); day < 1 || t.Day() != day {
			return fmt.Errorf("day %d does not exist every year in month %d", day, month)
		}
	}
	return nil
}

var (
	httpsRe = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]+)?$`)
	pinRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	siteRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

func validateUniFi(u UniFi) []error {
	var errs []error
	if !httpsRe.MatchString(u.URL) {
		errs = append(errs, fmt.Errorf("unifi %s: url must be https://host[:port] without a path", u.Name))
	}
	if !strings.HasPrefix(u.Creds, "/") {
		errs = append(errs, fmt.Errorf("unifi %s: creds must be an absolute path", u.Name))
	}
	if !pinRe.MatchString(u.Pin()) {
		errs = append(errs, fmt.Errorf("unifi %s: public_key_sha256 must be 64 hex digits", u.Name))
	}
	if !siteRe.MatchString(u.Site) {
		errs = append(errs, fmt.Errorf("unifi %s: site %q is not valid", u.Name, u.Site))
	}
	return errs
}

func (c *Config) validateHosts() []error {
	var errs []error
	seen := map[string]bool{}
	for _, h := range c.Hosts {
		if !nameRe.MatchString(h.Name) {
			errs = append(errs, fmt.Errorf("host: name %q must be lowercase letters, digits, and dashes", h.Name))
		}
		if seen[h.Name] {
			errs = append(errs, fmt.Errorf("host: duplicate name %q", h.Name))
		}
		seen[h.Name] = true
		if !sshRe.MatchString(h.SSH) {
			errs = append(errs, fmt.Errorf("host %s: ssh must be user@host", h.Name))
		}
		if h.SSHKey != "" && !strings.HasPrefix(h.SSHKey, "/") {
			errs = append(errs, fmt.Errorf("host %s: ssh_key must be an absolute path", h.Name))
		}
		for _, cmd := range []struct{ key, value string }{{"sftp_server", h.SFTPServer}, {"virsh", h.Virsh}, {"rm", h.Rm}} {
			if err := validateCommand(cmd.key, cmd.value); err != nil {
				errs = append(errs, fmt.Errorf("host %s: %w", h.Name, err))
			}
		}
	}
	return errs
}

// validateCommand checks a configured remote command. sshfs splits its -o
// options at commas, so commands cannot contain one.
func validateCommand(key, cmd string) error {
	if cmd == "" {
		return nil
	}
	if !strings.HasPrefix(cmd, "/") {
		return fmt.Errorf("%s %q must start with an absolute path", key, cmd)
	}
	if strings.ContainsAny(cmd, ",'\"\\$`;|&<>") {
		return fmt.Errorf("%s %q must be plain words without commas, quotes, or shell characters", key, cmd)
	}
	return nil
}

func validateFiles(f Files) []error {
	var errs []error
	if f.Host != "" && f.SMB != "" {
		errs = append(errs, fmt.Errorf("files %s: set host or smb, not both", f.Name))
	}
	if len(f.Paths) == 0 {
		errs = append(errs, fmt.Errorf("files %s: paths must not be empty", f.Name))
	}
	switch f.Transport() {
	case Local, OverSSH:
		for _, p := range f.Paths {
			if !strings.HasPrefix(p, "/") {
				errs = append(errs, fmt.Errorf("files %s: path %q must be absolute", f.Name, p))
			}
		}
	case OverSMB:
		if !smbRe.MatchString(f.SMB) {
			errs = append(errs, fmt.Errorf("files %s: smb must be //host/share", f.Name))
		}
		if !strings.HasPrefix(f.Creds, "/") {
			errs = append(errs, fmt.Errorf("files %s: creds must be an absolute path", f.Name))
		}
	}
	for _, p := range f.Paths {
		if strings.Contains(p, "..") {
			errs = append(errs, fmt.Errorf("files %s: path %q must not contain ..", f.Name, p))
		}
	}
	if f.WakeMAC != "" && !macRe.MatchString(f.WakeMAC) {
		errs = append(errs, fmt.Errorf("files %s: wake_mac %q is not a MAC address", f.Name, f.WakeMAC))
	}
	return errs
}
