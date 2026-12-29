#!/bin/sh

# This is the postStart hook of the device plugin. If it fails, kubelet restarts
# the container, so the plugin does not keep serving with a missing or old library.
set -e

# Check if the destination directory is provided as an argument
if [ -z "$1" ]; then
    echo "Usage: $0 <destination_directory>"
    exit 1
fi

# Source directory
SOURCE_DIR="/k8s-vgpu/lib/nvidia"

# Destination directory from the argument. Strip trailing slash so we can
# safely compose paths as "$DEST_DIR/$relative_path" below without producing
# double slashes, and so that the preload content we generate at the end
# matches the actual runtime layout exactly.
DEST_DIR="${1%/}"

if [ -z "$DEST_DIR" ]; then
    DEST_DIR="/"
fi


# Check if the destination directory exists, create it if it doesn't
if [ ! -d "$DEST_DIR" ]; then
    mkdir -p "$DEST_DIR"
fi

# Another run of this script can be active, so each one writes to a directory of
# its own. It is inside DEST_DIR because a rename is only atomic, and only keeps
# the SELinux label of DEST_DIR, on the same filesystem.
TMP_DIR=$(mktemp -d "$DEST_DIR/.vgpu-init.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT
trap 'exit 1' HUP INT TERM

# Running containers bind mount these files, and their processes have
# libvgpu.so mapped. Writing to a file in place changes the code under them and
# crashes them, so write a new file and rename it over the old name. Containers
# that are already running keep the old file.
install_file() {
    cp "$1" "$TMP_DIR/file"
    # -T fails if the destination is a directory, instead of moving into it.
    mv -fT "$TMP_DIR/file" "$2"
    echo "Copied: $1 -> $2"
}

# Traverse all files in the source directory
# A pipe would hide a failure of find.
find "$SOURCE_DIR" -type f > "$TMP_DIR/list"
while read -r source_file; do
    # Get the relative path of the source file
    relative_path="${source_file#$SOURCE_DIR/}"

    # ld.so.preload is intentionally NOT copied from the image source tree.
    # Its content is a runtime pointer to libvgpu.so and MUST match DEST_DIR,
    # otherwise vGPU isolation silently fails when the runtime dir is
    # customized away from the historical /usr/local/vgpu (e.g. via Helm).
    # We regenerate it from DEST_DIR at the end of this script.
    if [ "$relative_path" = "ld.so.preload" ]; then
        echo "Skipped managed file: $source_file"
        continue
    fi

    # Construct the destination file path
    dest_file="$DEST_DIR/$relative_path"

    # If the destination file doesn't exist, copy the source file
    if [ ! -f "$dest_file" ]; then
        # Create the parent directory of the destination file if it doesn't exist
        mkdir -p "$(dirname "$dest_file")"

        # Copy the file from source to destination
        install_file "$source_file" "$dest_file"
    else
        # Compare MD5 values of source and destination files
        source_md5=$(md5sum < "$source_file")
        dest_md5=$(md5sum < "$dest_file")

        # If MD5 values are different, copy the file
        if [ "$source_md5" != "$dest_md5" ]; then
            install_file "$source_file" "$dest_file"
        else
            echo "Skipped (same MD5): $source_file"
        fi
    fi
done < "$TMP_DIR/list"

# Regenerate ld.so.preload so it always points at the actual mounted
# libvgpu.so under DEST_DIR. Treating this file as runtime-generated (rather
# than a static packaged asset) is what keeps the preload path aligned with
# whatever runtime directory the chart passes in.
# Truncating it in place would let a process that a running container starts at
# that moment load no HAMi-core at all.
printf '%s/libvgpu.so\n' "$DEST_DIR" > "$TMP_DIR/file"
mv -fT "$TMP_DIR/file" "$DEST_DIR/ld.so.preload"
echo "Updated: $DEST_DIR/ld.so.preload -> $DEST_DIR/libvgpu.so"
