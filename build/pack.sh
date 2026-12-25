#!/usr/bin/env bash
# Packs build/bin/ccx for a release, and checks that the program in the package works.
#
#   build/pack.sh NAME VERSION
#
# creates build/bin/NAME.tar.gz (NAME.zip on Windows) with the folder ccx-VERSION. If VERSION is of
# the form v1.2.3, the program must have this version.
set -euo pipefail

name=$1 version=$2
folder=ccx-$version
cd "$(dirname "$0")/bin"

fail() {
	echo "::error title=Package::$name: $*"
	exit 1
}

exe=ccx archive=$name.tar.gz
if [ "$(uname -s)" != Linux ] && [ "$(uname -s)" != Darwin ]; then
	exe=ccx.exe archive=$name.zip
fi
rm -rf "$folder" "$archive" unpacked
mkdir "$folder" unpacked

# The program is copied by reading it, and written to the disk before it is packed. The package of
# v1.3.0 for Intel Macs had zeros in place of parts of the program. Probably tar took them for holes
# in the file, because the linker's output was not on the disk yet.
cat "$exe" > "$folder/$exe"
chmod +x "$folder/$exe"
if [ $exe = ccx.exe ]; then
	printf 'ccx.exe -ws -mine -miner.etherbase=0x123...fff\r\npause\r\n' > "$folder/run_for_mining.bat"
	7z a -tzip "$archive" "$folder" > /dev/null
	7z x -ounpacked "$archive" > /dev/null
else
	printf '#!/bin/sh\n./ccx -ws -mine -miner.etherbase=0x123...fff\n' > "$folder/run_for_mining.sh"
	chmod +x "$folder/run_for_mining.sh"
	sync
	tar -czf "$archive" "$folder"
	tar -xzf "$archive" -C unpacked
fi

# Only the unpacked program counts, because this is what people get
packed=unpacked/$folder/$exe
cmp "$exe" "$packed" || fail "the program in the package is damaged"
output=$("./$packed" version) || fail "the program in the package does not start"
echo "$output"
case $version in
v[0-9]*)
	number=${version#v}
	grep -qF "Version: ${number%%-*}-" <<< "$output" || fail "the program does not have the version $version"
	;;
esac

case $(uname -s) in
Darwin)
	# Without MACOSX_DEPLOYMENT_TARGET, it only runs on the macOS version of this computer or later
	oldest=$(otool -l "$packed" | awk '$1 == "minos" || ($1 == "version" && old) { print $2; exit } /LC_VERSION_MIN_MACOSX/ { old = 1 }')
	echo "Oldest macOS: $oldest"
	[ "$oldest" = "${MACOSX_DEPLOYMENT_TARGET:-}" ] || fail "needs macOS $oldest instead of ${MACOSX_DEPLOYMENT_TARGET:-(not set)}"
	;;
Linux)
	# A dynamic one would need the C library of this computer or a later one
	if readelf -l "$packed" | grep -q INTERP; then
		fail "the program is not linked statically"
	fi
	;;
esac
rm -rf "$folder" unpacked
echo "Created build/bin/$archive"
