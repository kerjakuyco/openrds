#!/bin/sh
# Disk work OpenRDS cannot do through Docker alone, done by a privileged
# container in the host's mount namespace:
# - the fixed-size ext4 image behind a capped database volume. Docker's local
#   driver can mount an existing ext4 device, but it cannot turn a file into a
#   loop device itself;
# - the disks attached to a server, such as a VPS provider's volumes: found,
#   formatted, mounted at boot and grown, with a folder per database on them.
set -eu

die() {
  echo "$*" >&2
  exit 1
}

link_ok() {
  # An engine upgrade gives the database a new disk: <project>-<generation>.
  # On an attached disk the disk's ID follows: <project>[-<generation>]-<disk>.
  printf '%s' "${OPENRDS_LINK:-}" | grep -Eq '^openrds-db-[a-f0-9]{32}(-[1-9][0-9]{0,8})?(-d[0-9a-f]{8})?$'
}

# A plain absolute path: letters, digits and ._-/ only, no "..", not the root.
path_ok() {
  case "$1" in
    / | *..* | *//* | *[!A-Za-z0-9._/-]*) return 1 ;;
    /?*) return 0 ;;
  esac
  return 1
}

image_ok() {
  link_ok || return 1
  printf '%s' "${OPENRDS_BYTES:-}" | grep -Eq '^[1-9][0-9]*$' || return 1
  case "${OPENRDS_IMAGE:-}" in
    *..* | [[:space:]]*) return 1 ;;
    */openrds_disk_images/_data/"$OPENRDS_LINK".img) ;;
    */openrds/images/"$OPENRDS_LINK".img) path_ok "$OPENRDS_IMAGE" || return 1 ;;
    *) return 1 ;;
  esac
}

disk_ok() {
  printf '%s' "${OPENRDS_DISK_ID:-}" | grep -Eq '^d[0-9a-f]{8}$' && path_ok "${OPENRDS_PATH:-}"
}

uuid_ok() {
  printf '%s' "${OPENRDS_UUID:-}" | grep -Eq '^[0-9A-Fa-f-]{8,36}$'
}

# A database's data volume on an attached disk, or its restore drill's.
volume_ok() {
  printf '%s' "${OPENRDS_VOLUME:-}" | grep -Eq '^openrds-db-[a-f0-9]{32}(-drill)?_data([1-9][0-9]{0,8})?_d[0-9a-f]{8}$'
}

host() {
  nsenter -t 1 -m env OPENRDS_IMAGE="${OPENRDS_IMAGE:-}" OPENRDS_LINK="${OPENRDS_LINK:-}" \
    OPENRDS_PATH="${OPENRDS_PATH:-}" OPENRDS_DEVICE="${OPENRDS_DEVICE:-}" \
    OPENRDS_FSTYPE="${OPENRDS_FSTYPE:-}" OPENRDS_DISK_ID="${OPENRDS_DISK_ID:-}" sh -c "$1"
}

# ---------- attached disks

# What is mounted at a host path: its device number, as in /proc/1/mountinfo.
mounted_at() {
  awk -v p="$1" '$5 == p { n = $3 } END { print n }' /proc/1/mountinfo
}

# The disk at OPENRDS_PATH is the one OpenRDS prepared as OPENRDS_DISK_ID.
marker_ok() {
  [ "$(cat "/proc/1/root$OPENRDS_PATH/openrds/.disk" 2>/dev/null)" = "$OPENRDS_DISK_ID" ]
}

need_marker() {
  marker_ok || die "the disk is not mounted at $OPENRDS_PATH"
}

# A whole disk or a partition, named the way Linux names them.
device_ok() {
  if printf '%s' "${OPENRDS_DEVICE:-}" | grep -Eq '^/dev/((sd|vd|xvd|hd)[a-z]{1,2}[0-9]{0,3}|nvme[0-9]{1,3}n[0-9]{1,3}(p[0-9]{1,3})?)$'; then
    [ -b "$OPENRDS_DEVICE" ]
    return
  fi
  # Tests stand in loop devices for disks, backed by files in OPENRDS_TEST_LOOPS.
  [ -n "${OPENRDS_TEST_LOOPS:-}" ] && path_ok "$OPENRDS_TEST_LOOPS" || return 1
  printf '%s' "$OPENRDS_DEVICE" | grep -Eq '^/dev/loop[0-9]{1,4}$' && [ -b "$OPENRDS_DEVICE" ] || return 1
  case "$(losetup -l -n -O BACK-FILE "$OPENRDS_DEVICE" 2>/dev/null | sed 's/ *$//')" in
    "$OPENRDS_TEST_LOOPS"/*) return 0 ;;
  esac
  return 1
}

# Why the device, or a partition on it, is in use: mounted, swap, or held by
# LVM, RAID or encryption. Nothing when it is free.
busy() {
  name=${OPENRDS_DEVICE#/dev/}
  for sys in "/sys/class/block/$name" "/sys/class/block/$name/$name"*; do
    if [ ! -f "$sys/dev" ]; then
      continue
    fi
    part=${sys##*/}
    if [ -n "$(awk -v d="$(cat "$sys/dev")" '$3 == d { print $5; exit }' /proc/1/mountinfo)" ]; then
      echo "/dev/$part is mounted"
      return
    fi
    if [ -n "$(ls -A "$sys/holders" 2>/dev/null)" ]; then
      echo "/dev/$part is in use by $(ls "$sys/holders" | head -n 1)"
      return
    fi
    if grep -q "^/dev/$part " /proc/swaps; then
      echo "/dev/$part is used as swap"
      return
    fi
  done
}

has_partitions() {
  name=${OPENRDS_DEVICE#/dev/}
  for sys in "/sys/class/block/$name/$name"*; do
    if [ -f "$sys/partition" ]; then
      return 0
    fi
  done
  return 1
}

# Mount the device at OPENRDS_PATH. The folder underneath refuses new files,
# so nothing lands on the system disk while the disk is not mounted.
mount_disk() {
  number=$(cat "/sys/class/block/${OPENRDS_DEVICE#/dev/}/dev")
  current=$(mounted_at "$OPENRDS_PATH")
  if [ -z "$current" ]; then
    host '
      set -eu
      mkdir -p "$OPENRDS_PATH"
      chattr +i "$OPENRDS_PATH" 2>/dev/null || true
      mount -t "$OPENRDS_FSTYPE" -o noatime "$OPENRDS_DEVICE" "$OPENRDS_PATH"
    '
  elif [ "$current" != "$number" ]; then
    die "another filesystem is mounted at $OPENRDS_PATH"
  fi
}

# OpenRDS keeps everything under openrds/ on the disk: a folder per database
# volume, the images of capped databases, and a marker naming the disk.
make_folders() {
  holder=$(cat "/proc/1/root$OPENRDS_PATH/openrds/.disk" 2>/dev/null || true)
  if [ -n "$holder" ] && [ "$holder" != "$OPENRDS_DISK_ID" ]; then
    die "the disk already holds OpenRDS data of another disk entry ($holder)"
  fi
  host '
    set -eu
    mkdir -p "$OPENRDS_PATH/openrds/volumes" "$OPENRDS_PATH/openrds/images"
    chmod 0711 "$OPENRDS_PATH/openrds"
    chmod 0700 "$OPENRDS_PATH/openrds/volumes" "$OPENRDS_PATH/openrds/images"
    printf "%s\n" "$OPENRDS_DISK_ID" > "$OPENRDS_PATH/openrds/.disk"
  '
  need_marker
}

# Replace OpenRDS's fstab entry for the disk with $1, or remove it when $1 is
# empty. Other lines stay as they are; the previous file is kept beside it.
fstab_set() {
  path_ok "${OPENRDS_FSTAB:-/etc/fstab}" || die "invalid fstab path"
  f="/proc/1/root${OPENRDS_FSTAB:-/etc/fstab}"
  if [ ! -f "$f" ]; then
    : >"$f"
  fi
  tmp="$f.openrds-new"
  awk -v mark="# openrds disk $OPENRDS_DISK_ID" '
    $0 == mark { skip = 1; next }
    skip { skip = 0; next }
    { print }' "$f" >"$tmp"
  if [ -n "$1" ]; then
    printf '# openrds disk %s\n%s\n' "$OPENRDS_DISK_ID" "$1" >>"$tmp"
  fi
  if cmp -s "$f" "$tmp"; then
    rm -f "$tmp"
    return
  fi
  cp "$f" "$f.openrds-previous"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$f"
  nsenter -t 1 -m systemctl daemon-reload >/dev/null 2>&1 || true
}

fstab_add() {
  options=defaults,noatime,nofail
  # Docker waits for the disk at boot, but still starts without it.
  if [ -d /proc/1/root/run/systemd/system ]; then
    options="$options,x-systemd.device-timeout=30s,x-systemd.before=docker.service"
  fi
  fstab_set "UUID=$1 $OPENRDS_PATH $2 $options 0 0"
}

# Everything Go needs to tell the disks apart, in sections.
scan() {
  # Ask SCSI disks for their size again: a volume the provider enlarged
  # shows its new size only after a rescan.
  for uuid in ${OPENRDS_RESCAN:-}; do
    if ! printf '%s' "$uuid" | grep -Eq '^[0-9A-Fa-f-]{8,36}$'; then
      continue
    fi
    for dev in $(blkid -o device -t UUID="$uuid" 2>/dev/null || true); do
      if [ -w "/sys/class/block/${dev#/dev/}/device/rescan" ]; then
        echo 1 >"/sys/class/block/${dev#/dev/}/device/rescan" 2>/dev/null || true
      fi
    done
  done
  echo "== lsblk"
  lsblk -J -b -o NAME,KNAME,PATH,MAJ:MIN,TYPE,SIZE,FSTYPE,PTTYPE,UUID,LABEL,MODEL,SERIAL,RO,RM,PKNAME
  echo "== loops"
  losetup -l -J -O NAME,BACK-FILE 2>/dev/null || echo '{"loopdevices":[]}'
  echo "== mounts"
  cat /proc/1/mountinfo
  echo "== swaps"
  cat /proc/swaps
  echo "== holders"
  for d in /sys/class/block/*; do
    if [ -n "$(ls -A "$d/holders" 2>/dev/null)" ]; then
      echo "${d##*/}"
    fi
  done
  echo "== byid"
  for l in /proc/1/root/dev/disk/by-id/*; do
    if [ -L "$l" ]; then
      echo "${l##*/} $(readlink "$l")"
    fi
  done
  # Space on each filesystem of a block device, read where all of it is
  # mounted, and the OpenRDS disk it holds, if any.
  echo "== space"
  awk '{ split($3, n, ":"); if (n[1] != 0 && $4 == "/" && !seen[$3]++) print $3, $5 }' /proc/1/mountinfo |
    while read -r number mp; do
      case "$mp" in *\\*) continue ;; esac
      if s=$(stat -f -c '%S %b %f %a' "/proc/1/root$mp" 2>/dev/null); then
        echo "$number $s $(cat "/proc/1/root$mp/openrds/.disk" 2>/dev/null || echo -) $mp"
      fi
    done
  if path_ok "${OPENRDS_DOCKER_ROOT:-}"; then
    echo "== docker"
    stat -f -c '%S %b %f %a' "/proc/1/root$OPENRDS_DOCKER_ROOT"
  fi
  echo "== systemd"
  if [ -d /proc/1/root/run/systemd/system ]; then echo yes; else echo no; fi
}

prepare() {
  disk_ok || die "invalid disk request"
  device_ok || die "${OPENRDS_DEVICE:-} is not a disk OpenRDS can use"
  why=$(busy)
  [ -z "$why" ] || die "$why. OpenRDS uses only disks nothing else uses."
  case "${OPENRDS_MODE:-}" in
    format)
      found=$(wipefs -n -O TYPE --noheadings "$OPENRDS_DEVICE" 2>/dev/null | tr '\n' ' ' | sed 's/ *$//')
      if [ -n "$found" ] || has_partitions; then
        # Erasing takes the device's own name, typed by a person.
        [ "${OPENRDS_ERASE:-}" = "$OPENRDS_DEVICE" ] ||
          die "$OPENRDS_DEVICE is not empty (${found:-partitions}). It was left unchanged."
        wipefs -a -q "$OPENRDS_DEVICE"
        blockdev --rereadpt "$OPENRDS_DEVICE" 2>/dev/null || true
      fi
      # Without orphan_file, kernels before 5.15 mount it too.
      mkfs.ext4 -q -F -m 0 -L "openrds-${OPENRDS_DISK_ID#d}" -O ^orphan_file "$OPENRDS_DEVICE"
      ;;
    keep)
      case "$(blkid -p -o value -s TYPE "$OPENRDS_DEVICE" 2>/dev/null || true)" in
        ext4 | xfs) ;;
        *) die "OpenRDS keeps data only on ext4 and XFS filesystems" ;;
      esac
      ;;
    *) die "invalid disk request" ;;
  esac
  OPENRDS_FSTYPE=$(blkid -p -o value -s TYPE "$OPENRDS_DEVICE")
  uuid=$(blkid -p -o value -s UUID "$OPENRDS_DEVICE")
  [ -n "$uuid" ] || die "the filesystem on $OPENRDS_DEVICE has no UUID"
  export OPENRDS_FSTYPE
  mount_disk
  make_folders
  fstab_add "$uuid" "$OPENRDS_FSTYPE"
  echo "$uuid $OPENRDS_FSTYPE"
}

# A filesystem someone else mounted, such as a volume the provider mounts by
# itself: OpenRDS adds its folders and leaves the mount alone.
adopt() {
  disk_ok || die "invalid disk request"
  current=$(mounted_at "$OPENRDS_PATH")
  [ -n "$current" ] || die "nothing is mounted at $OPENRDS_PATH"
  device_ok || die "${OPENRDS_DEVICE:-} is not a disk OpenRDS can use"
  [ "$(cat "/sys/class/block/${OPENRDS_DEVICE#/dev/}/dev")" = "$current" ] ||
    die "$OPENRDS_DEVICE is not the disk mounted at $OPENRDS_PATH"
  OPENRDS_FSTYPE=$(blkid -p -o value -s TYPE "$OPENRDS_DEVICE")
  case "$OPENRDS_FSTYPE" in
    ext4 | xfs) ;;
    *) die "OpenRDS keeps data only on ext4 and XFS filesystems" ;;
  esac
  uuid=$(blkid -p -o value -s UUID "$OPENRDS_DEVICE")
  [ -n "$uuid" ] || die "the filesystem on $OPENRDS_DEVICE has no UUID"
  make_folders
  echo "$uuid $OPENRDS_FSTYPE"
}

# Mount a disk OpenRDS manages when it is not mounted, as after a restart of
# a server without fstab, or a disk attached late.
remount() {
  disk_ok && uuid_ok || die "invalid disk request"
  if [ -n "$(mounted_at "$OPENRDS_PATH")" ]; then
    need_marker
    return
  fi
  devices=$(blkid -o device -t UUID="$OPENRDS_UUID" 2>/dev/null || true)
  case "$(printf '%s\n' "$devices" | grep -c .)" in
    0) die "the disk is not attached to this server" ;;
    1) ;;
    *) die "more than one disk has filesystem $OPENRDS_UUID: $(echo $devices)" ;;
  esac
  OPENRDS_DEVICE=$devices
  OPENRDS_FSTYPE=$(blkid -p -o value -s TYPE "$OPENRDS_DEVICE")
  export OPENRDS_DEVICE OPENRDS_FSTYPE
  mount_disk
  need_marker
}

# Stop using a disk no database keeps data on. Its other files stay.
release() {
  disk_ok || die "invalid disk request"
  root="/proc/1/root$OPENRDS_PATH/openrds"
  mounted=$(mounted_at "$OPENRDS_PATH")
  if [ -n "$mounted" ]; then
    need_marker
    [ -z "$(ls -A "$root/volumes" 2>/dev/null)" ] && [ -z "$(ls -A "$root/images" 2>/dev/null)" ] ||
      die "databases still keep data on this disk"
    rm -f "$root/.disk"
    rmdir "$root/volumes" "$root/images" "$root" 2>/dev/null || true
  fi
  if [ "${OPENRDS_MANAGED:-}" = 1 ]; then
    if [ -n "$mounted" ] && ! host 'umount "$OPENRDS_PATH"'; then
      make_folders
      die "something still uses $OPENRDS_PATH, so the disk stays mounted"
    fi
    fstab_set ""
    host 'chattr -i "$OPENRDS_PATH" 2>/dev/null || true; rmdir "$OPENRDS_PATH" 2>/dev/null || true'
  fi
}

# Online: the filesystem is mounted at /disk in this container, where
# resize2fs and xfs_growfs look for it.
grow() {
  disk_ok && uuid_ok || die "invalid disk request"
  [ "$(cat /disk/openrds/.disk 2>/dev/null)" = "$OPENRDS_DISK_ID" ] || die "the disk is not mounted at $OPENRDS_PATH"
  devices=$(blkid -o device -t UUID="$OPENRDS_UUID" 2>/dev/null || true)
  [ "$(printf '%s\n' "$devices" | grep -c .)" = 1 ] || die "cannot tell which device holds filesystem $OPENRDS_UUID"
  name=${devices#/dev/}
  # A provider's resize reaches SCSI disks after a rescan; virtio and NVMe
  # disks notice by themselves.
  if [ -w "/sys/class/block/$name/device/rescan" ]; then
    echo 1 >"/sys/class/block/$name/device/rescan" || true
  fi
  source=$(awk '$2 == "/disk" { s = $1 } END { print s }' /proc/self/mounts)
  case "$source" in
    /dev/*) if [ ! -e "$source" ]; then mkdir -p "$(dirname "$source")" && ln -sfn "$devices" "$source"; fi ;;
  esac
  case "$(blkid -p -o value -s TYPE "$devices")" in
    ext4) resize2fs "$devices" ;;
    xfs) xfs_growfs /disk ;;
    *) die "OpenRDS grows only ext4 and XFS filesystems" ;;
  esac
}

case "${1:-}" in
  check)
    if ! out=$(nsenter -t 1 -m losetup -f 2>&1); then
      echo "no free loop device on the host: ${out:-losetup failed}" >&2
      exit 1
    fi
    # Attaching uses the host's losetup options; BusyBox's lacks them.
    if ! nsenter -t 1 -m losetup --version 2>/dev/null | grep -q util-linux; then
      echo "the host's losetup is not util-linux; install util-linux on the server" >&2
      exit 1
    fi
    ;;
  attach)
    image_ok || { echo "invalid disk image request" >&2; exit 1; }
    file=$(basename "$OPENRDS_IMAGE")
    if [ ! -f "/images/$file" ]; then
      truncate -s "$OPENRDS_BYTES" "/images/$file"
      mkfs.ext4 -q -F -m 0 "/images/$file"
    fi
    actual=$(stat -c %s "/images/$file")
    [ "$actual" = "$OPENRDS_BYTES" ] || {
      echo "existing disk image is ${actual} bytes, not ${OPENRDS_BYTES}; it was left unchanged" >&2
      exit 1
    }
    sync
    host '
      set -eu
      loop=$(losetup -j "$OPENRDS_IMAGE" | sed -n "s/:.*//p" | head -n 1)
      if [ -z "$loop" ]; then
        if ! loop=$(losetup -f --show --direct-io=on "$OPENRDS_IMAGE" 2>/dev/null); then
          loop=$(losetup -f --show "$OPENRDS_IMAGE")
        fi
      fi
      mkdir -p /dev/openrds
      ln -sfn "$loop" "/dev/openrds/$OPENRDS_LINK"
    '
    ;;
  detach)
    image_ok || { echo "invalid disk image request" >&2; exit 1; }
    host '
      set -eu
      loop=$(losetup -j "$OPENRDS_IMAGE" | sed -n "s/:.*//p" | head -n 1)
      rm -f "/dev/openrds/$OPENRDS_LINK"
      if [ -n "$loop" ]; then
        losetup -d "$loop"
      fi
    '
    rm -f "/images/$(basename "$OPENRDS_IMAGE")"
    ;;
  resize)
    image_ok || { echo "invalid disk image request" >&2; exit 1; }
    file=$(basename "$OPENRDS_IMAGE")
    [ -f "/images/$file" ] || { echo "disk image not found" >&2; exit 1; }
    host '
      set -eu
      loop=$(losetup -j "$OPENRDS_IMAGE" | sed -n "s/:.*//p" | head -n 1)
      if [ -n "$loop" ] && grep -q "^$loop " /proc/mounts; then
        echo "Stop the database before changing its disk limit." >&2
        exit 1
      fi
      if grep -q "^/dev/openrds/$OPENRDS_LINK " /proc/mounts; then
        echo "Stop the database before changing its disk limit." >&2
        exit 1
      fi
      if [ -n "$loop" ]; then
        losetup -d "$loop"
      fi
      rm -f "/dev/openrds/$OPENRDS_LINK"
    '
    set +e
    e2fsck -f -p "/images/$file"
    status=$?
    set -e
    [ "$status" -le 1 ] || { echo "Filesystem check failed. The disk image was left unchanged." >&2; exit 1; }
    old=$(stat -c %s "/images/$file")
    kb=$((OPENRDS_BYTES / 1024))
    if [ "$OPENRDS_BYTES" -gt "$old" ]; then
      truncate -s "$OPENRDS_BYTES" "/images/$file"
      if ! resize2fs "/images/$file" "${kb}K"; then
        truncate -s "$old" "/images/$file"
        echo "Could not grow the filesystem. The previous size was restored." >&2
        exit 1
      fi
    elif [ "$OPENRDS_BYTES" -lt "$old" ]; then
      if ! resize2fs "/images/$file" "${kb}K"; then
        echo "The data does not fit in the smaller limit. The disk was left unchanged." >&2
        exit 1
      fi
      truncate -s "$OPENRDS_BYTES" "/images/$file"
    else
      resize2fs "/images/$file" "${kb}K"
    fi
    sync
    host '
      set -eu
      if ! loop=$(losetup -f --show --direct-io=on "$OPENRDS_IMAGE" 2>/dev/null); then
        loop=$(losetup -f --show "$OPENRDS_IMAGE")
      fi
      mkdir -p /dev/openrds
      ln -sfn "$loop" "/dev/openrds/$OPENRDS_LINK"
    '
    ;;
  grow-image)
    # A larger limit while the database runs: the image grows, the loop
    # device learns its new size, and ext4 grows online. The database's
    # volume is mounted at /data here, so resize2fs finds it mounted.
    image_ok || { echo "invalid disk image request" >&2; exit 1; }
    file=$(basename "$OPENRDS_IMAGE")
    [ -f "/images/$file" ] || die "disk image not found"
    old=$(stat -c %s "/images/$file")
    [ "$OPENRDS_BYTES" -gt "$old" ] || die "A running database's disk limit can only grow. Stop it to make the limit smaller."
    [ "$(awk '$2 == "/data" { s = $1 } END { print s }' /proc/self/mounts)" = "/dev/openrds/$OPENRDS_LINK" ] ||
      die "the database's disk is not in use; change its limit while it is stopped instead"
    loop=$(nsenter -t 1 -m losetup -j "$OPENRDS_IMAGE" | sed -n "s/:.*//p" | head -n 1)
    [ -n "$loop" ] || die "the disk image is not attached"
    truncate -s "$OPENRDS_BYTES" "/images/$file"
    nsenter -t 1 -m losetup -c "$loop"
    mkdir -p /dev/openrds
    ln -sfn "$loop" "/dev/openrds/$OPENRDS_LINK"
    if ! resize2fs "/dev/openrds/$OPENRDS_LINK"; then
      blocks=$(dumpe2fs -h "/dev/openrds/$OPENRDS_LINK" 2>/dev/null | awk -F: '/^Block count/ { c = $2 } /^Block size/ { s = $2 } END { printf "%.0f", c * s }')
      if [ -n "$blocks" ] && [ "$blocks" -le "$old" ]; then
        truncate -s "$old" "/images/$file"
        nsenter -t 1 -m losetup -c "$loop"
        die "Could not grow the filesystem while the database runs. Nothing changed; stop the database and resize it then."
      fi
      die "The filesystem grew only partly. Stop and start the database, then resize it again."
    fi
    ;;
  scan) scan ;;
  prepare) prepare ;;
  adopt) adopt ;;
  mount) remount ;;
  release) release ;;
  grow) grow ;;
  volume-dir)
    disk_ok && volume_ok || die "invalid volume request"
    need_marker
    mkdir -p "/proc/1/root$OPENRDS_PATH/openrds/volumes/$OPENRDS_VOLUME"
    ;;
  purge)
    disk_ok && volume_ok || die "invalid volume request"
    need_marker
    rm -rf "/proc/1/root$OPENRDS_PATH/openrds/volumes/$OPENRDS_VOLUME"
    ;;
  copy)
    # A stopped database's files, from one volume to another.
    [ -d /from ] && [ -d /to ] || die "invalid copy request"
    rsync -aHS --numeric-ids --delete --exclude=/lost+found /from/ /to/
    sync
    ;;
  *)
    echo "usage: disk-helper check|attach|detach|resize|grow-image|scan|prepare|adopt|mount|release|grow|volume-dir|purge|copy" >&2
    exit 64
    ;;
esac
