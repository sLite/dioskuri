package disks

import (
	"errors"
	"testing"
)

// Trimmed lsblk output from the server on 2026-11-02, plus an ext4 partition.
const lsblkJSON = `{"blockdevices": [
 {"name":"sda","path":"/dev/sda","type":"disk","fstype":null,"label":null,"uuid":null,"size":3000592982016,"model":"ST3000DM001-9YN166","serial":"00000000000000000000","tran":"usb","mountpoints":[null],
  "children":[{"name":"sda1","path":"/dev/sda1","type":"part","fstype":"ext4","label":"castor","uuid":"aaaa-1111","size":3000591916544,"model":null,"serial":null,"tran":null,"mountpoints":[null]}]},
 {"name":"sdb","path":"/dev/sdb","type":"disk","fstype":null,"label":null,"uuid":null,"size":3000592982016,"model":"WDC WD30EFRX-68EUZN0","serial":"0","tran":"usb","mountpoints":[null],
  "children":[{"name":"sdb1","path":"/dev/sdb1","type":"part","fstype":"crypto_LUKS","label":null,"uuid":"90e38e14","size":1,"model":null,"serial":null,"tran":null,"mountpoints":[null],
   "children":[{"name":"luks","path":"/dev/mapper/luks","type":"crypt","fstype":"ext4","uuid":"x","size":1,"mountpoints":[null]}]}]},
 {"name":"nvme0n1","path":"/dev/nvme0n1","type":"disk","fstype":null,"uuid":null,"size":2000000000000,"model":"NVMe","tran":"nvme","mountpoints":[null],
  "children":[{"name":"nvme0n1p2","path":"/dev/nvme0n1p2","type":"part","fstype":"btrfs","uuid":"root","size":1,"mountpoints":["/","/var"]}]}
]}`

func TestParseAndFind(t *testing.T) {
	devs, err := parse([]byte(lsblkJSON))
	if err != nil {
		t.Fatal(err)
	}
	fs, disk, ok := ByUUID(devs, "AAAA-1111")
	if !ok || fs.Path != "/dev/sda1" || disk.Path != "/dev/sda" {
		t.Errorf("ByUUID = %+v %+v %v", fs, disk, ok)
	}
	if _, _, ok := ByUUID(devs, "missing"); ok {
		t.Error("found missing uuid")
	}
}

func TestCheckEligible(t *testing.T) {
	devs, _ := parse([]byte(lsblkJSON))
	if err := CheckEligible(devs[0], false); err != nil {
		t.Errorf("sda: %v", err)
	}
	if err := CheckEligible(devs[1], false); !errors.Is(err, ErrNotEligible) {
		t.Errorf("sdb with open LUKS: %v", err)
	}
	if err := CheckEligible(devs[2], true); !errors.Is(err, ErrNotEligible) {
		t.Errorf("mounted nvme: %v", err)
	}
	if err := CheckEligible(devs[0].Children[0], false); !errors.Is(err, ErrNotEligible) {
		t.Errorf("partition: %v", err)
	}
	usbless := devs[0]
	usbless.Tran = "sata"
	if err := CheckEligible(usbless, false); !errors.Is(err, ErrNotEligible) {
		t.Errorf("sata disk: %v", err)
	}
}
