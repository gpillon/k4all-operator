# Made by k4all-operator for the node join request new-worker.
# It has the data with which a machine joins the cluster: a secret.
text --non-interactive

lang en_US.UTF-8
keyboard us
timezone UTC --utc

rootpw --lock
user --name=core --groups=wheel --iscrypted --password=$6$examplesalt$xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
sshkey --username=core "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample01 admin@example"
sshkey --username=core "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample01 admin@example 2"

network --bootproto=static --device=52:54:00:12:34:56 --ip=192.0.2.20 --netmask=255.255.255.0 --gateway=192.0.2.1 --nameserver=192.0.2.1,192.0.2.2 --activate --onboot=on
services --enabled=sshd

ostreecontainer --url=ghcr.io/gpillon/k4all-bootc@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef --transport=registry

# The one disk that the request names. The rest of the layout is in the file
# that %pre writes after Cloister said yes. Without that file nothing begins.
ignoredisk --only-use=/dev/disk/by-id/ata-EXAMPLE_1234
%include /tmp/k4all-disk.ks

reboot

%addon com_k4all_installer --role=worker
{
  "joinNode": {
    "join": {
      "endpoint": "192.0.2.10:6443",
      "token": "abcdef.0123456789abcdef",
      "caCertHashes": [
        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
      ],
      "expiresAt": "2030-01-31T12:00:00Z"
    },
    "version": 1
  },
  "networking": {
    "firewalld": {
      "enabled": false
    }
  }
}
%end

%pre --interpreter=/bin/bash --erroronfail --log=/tmp/k4all-pre.log
set -uo pipefail
umask 077
rm -f /tmp/k4all-disk.ks
disk='/dev/disk/by-id/ata-EXAMPLE_1234'
bytes=500107862016

# The system of the installer has no command base64.
decode() { python3 -c 'import base64, sys; sys.stdout.buffer.write(base64.b64decode(sys.stdin.read().strip(), validate=True))'; }

decode > /tmp/k4all-ca.crt <<< '@CLOISTER_CA@'
echo 'Authorization: Bearer @CLOISTER_TOKEN@' > /tmp/k4all-auth
# k4all-report EVENT TEXT tells Cloister, without anything secret, and prints
# the status of the answer: 000 for none. A key of the cluster's certificates is
# hidden also when its end was cut off.
cat > /tmp/k4all-report <<'REPORT'
url='@CLOISTER_URL@'
printf '%s' "$2" |
  sed -E 's/[a-z0-9]{6}\.[a-z0-9]{16}/(hidden)/g; s/[0-9a-f]{32,}/(hidden)/g; s/\$(y|5|6|2[aby])\$[^ "]+/(hidden)/g' |
  cut -c1-900 |
  curl -sS -o /dev/null -w '%{http_code}' --max-time 20 --cacert /tmp/k4all-ca.crt \
    -H @/tmp/k4all-auth --data-binary @- "$url/installer/v1/$1"
REPORT

stop() {
  rm -f /tmp/k4all-disk.ks
  bash /tmp/k4all-report failed "$1 Nothing was erased." > /dev/null
  echo "$1"
  for console in $(cat /sys/class/tty/console/active); do
    printf '\r\n\r\n K4ALL: THE INSTALLATION STOPPED\r\n %s\r\n Nothing was written to any disk.\r\n\r\n' "$1" > "/dev/$console"
  done
  exit 1
}

[ -s /tmp/k4all-ca.crt ] || stop 'The certificate of Cloister cannot be read.'
serial=$(decode <<< 'RVhBTVBMRSAxMjM0') || stop 'The serial number of the disk cannot be read.'

# The image comes from this registry, and the machine has no proxy. 200 and 401 are
# what a registry answers to who has no login: with anything else the image would
# not come either, and the disk would be empty by then.
registry='ghcr.io'
while :; do
  code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 20 "https://$registry/v2/" 2> /tmp/k4all-registry.err)
  case $code in
    200 | 401) break ;;
  esac
  if [ "$SECONDS" -ge 60 ]; then
    why=$(sed -n 1p /tmp/k4all-registry.err)
    stop "This machine cannot reach the registry $registry, which has the system for its disk (answer $code${why:+, $why}). It needs a direct way there, without a proxy: look at its DNS server, its gateway and the firewall."
  fi
  sleep 5
done

# Only the answer 200 allows a write to a disk.
while :; do
  code=$(bash /tmp/k4all-report started 'The installer runs.')
  case $code in
    000 | 5??) [ "$SECONDS" -lt 155 ] || break; sleep 5 ;;
    *) break ;;
  esac
done
[ "$code" = 200 ] || stop "Cloister did not let this installation begin (answer $code): the approval ended, the boot media was revoked, the host was deleted, or Cloister cannot be reached."

udevadm settle --timeout=30
real=$(readlink -e "$disk") && [ -b "$real" ] || stop "The disk $disk is not in this machine."
size=$(blockdev --getsize64 "$real")
[ "$size" = "$bytes" ] || stop "The disk $disk has $size bytes and not $bytes: it is not the disk of the request."
# The serial numbers of the disk, from the places where Cloister looks. Two disks
# can have one name, and it can lead to the other one in this kernel.
serials=$({
  udevadm info --query=property --name="$real" | sed -nE 's/^(ID_SCSI_SERIAL|ID_SERIAL_SHORT)=//p'
  for file in serial device/serial; do
    cat "/sys/block/${real#/dev/}/$file" 2> /dev/null && echo
  done
} | sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//; /^$/d')
[ -z "$serial" ] || grep -qxF -e "$serial" <<< "$serials" ||
  stop "The disk $disk has the serial number ${serials//$'\n'/ or } and not $serial: it is not the disk of the request."
python3 /usr/share/anaconda/addons/com_k4all_installer/storage_layout.py \
  --output /tmp/k4all-layout.ks --disk "$real" --os-percent 80 > /dev/null 2> /tmp/k4all-layout.err ||
  stop "There is no layout for the disk $disk: $(tail -n 1 /tmp/k4all-layout.err)"
# It also names the disks with the vg_data of an earlier k4all.
grep -qxF "ignoredisk --only-use=${real#/dev/}" /tmp/k4all-layout.ks ||
  stop "Another disk of this machine has the volume group vg_data of an earlier k4all. Erase that disk or take it out."

grep -v '^ignoredisk ' /tmp/k4all-layout.ks > /tmp/k4all-disk.ks || stop "The layout for the disk $disk is empty."

(
  while sleep 30; do
    percent=5 text='The installer prepares the disk.'
    if mountpoint -q /mnt/sysimage; then
      mib=$(df -m --output=used /mnt/sysimage | tail -n 1 | tr -dc 0-9)
      # An estimate: a node that was just installed has about 4400 MiB.
      percent=$((15 + ${mib:-0} * 70 / 4400))
      [ "$percent" -le 85 ] || percent=85
      text="The system is written to the disk: ${mib:-0} MiB."
    fi
    [ "$(bash /tmp/k4all-report "progress?percent=$percent" "$text")" != 409 ] || break
  done
) < /dev/null > /dev/null 2>&1 &
exit 0
%end

%onerror --interpreter=/bin/bash
python3 /usr/share/anaconda/addons/com_k4all_installer/join_volume.py --failed
# The last error with all its lines: the reason is in the later ones. Without one, the end of a traceback.
why=$(awk '/^[0-9][0-9:,]* [A-Z]+ / { err = / ERR /; crt = / CRT /; if (err) text = "" }
  err && NF { text = text " " $0 }
  crt && NF { last = $0 }
  END { print text ? substr(text, 2) : last }' /tmp/anaconda.log | cut -c1-800)
bash /tmp/k4all-report failed "The installer stopped, and the disk can be partly written. ${why:-Look at the screen of the machine.}"
%end

%post --interpreter=/bin/bash --erroronfail
echo "core ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/core
%end

%post --nochroot --interpreter=/bin/bash
for try in 1 2 3 4 5 6 7 8 9 10 11 12; do
  case $(bash /tmp/k4all-report written 'The disk is written.') in
    000 | 5??) sleep 5 ;;
    *) break ;;
  esac
done
%end
