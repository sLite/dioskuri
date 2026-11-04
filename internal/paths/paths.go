// Package paths holds the fixed filesystem locations and executables used on
// the server. Executables are absolute so behavior does not depend on PATH.
package paths

const (
	ConfigFile = "/etc/dioskuri/config.toml"
	StateDir   = "/var/lib/dioskuri"
	HistoryDB  = "/var/lib/dioskuri/history.db"
	StageDir   = "/var/lib/dioskuri/stage"
	CacheDir   = "/var/cache/dioskuri/restic"
	DiskMount  = "/mnt/dioskuri"
	RuntimeDir = "/run/dioskuri"
	SourceDir  = "/run/dioskuri/src"
	Socket     = "/run/dioskuri/agent.sock"

	// RepoSubdir is the restic repository directory on a backup disk.
	RepoSubdir = "restic"

	// RcloneConfig holds the rclone remotes and their OAuth tokens.
	RcloneConfig = "/etc/dioskuri/creds/rclone.conf"

	WebUser = "dioskuri"
)

// Executables on the server (openSUSE Leap 16.1).
const (
	Restic   = "/usr/bin/restic"
	SSH      = "/usr/bin/ssh"
	SSHFS    = "/usr/bin/sshfs"
	Mount    = "/usr/bin/mount"
	Umount   = "/usr/bin/umount"
	Lsblk    = "/usr/bin/lsblk"
	Udevadm  = "/usr/bin/udevadm"
	Sync     = "/usr/bin/sync"
	Sendmail = "/usr/sbin/sendmail"
	Wipefs   = "/usr/sbin/wipefs"
	Sfdisk   = "/usr/sbin/sfdisk"
	MkfsExt4 = "/usr/sbin/mkfs.ext4"
	Blockdev = "/usr/sbin/blockdev"
	Virsh    = "/usr/bin/virsh"
	Rclone   = "/usr/bin/rclone"
)

// Required lists executables the agent checks at startup.
var Required = []string{Restic, SSH, SSHFS, Mount, Umount, Lsblk, Udevadm, Sync, Sendmail, Blockdev, Virsh, Rclone}
