#!/bin/sh
set -eu

fyne_tools_version="v1.7.2"
windows_usbip_tags="with_system_vboxusb,with_external_usbip_drivers"
usbipd_msi_name="usbipd-win_5.3.0_x64.msi"
usbipd_msi_url="https://github.com/dorssel/usbipd-win/releases/download/v5.3.0/$usbipd_msi_name"
usbipd_msi_sha256="1c984914aec944de19b64eff232421439629699f8138e3ddc29301175bc6d938"
opencore_amr_version="0.1.6"
opencore_amr_tarball_name="opencore-amr-$opencore_amr_version.tar.gz"
opencore_amr_primary_url="https://deb.debian.org/debian/pool/main/o/opencore-amr/opencore-amr_${opencore_amr_version}.orig.tar.gz"
opencore_amr_fallback_url="https://downloads.sourceforge.net/project/opencore-amr/opencore-amr/$opencore_amr_tarball_name"
opencore_amr_sha256="483eb4061088e2b34b358e47540b5d495a96cd468e361050fae615b1809dc4a1"
vo_amrwbenc_version="0.1.3"
vo_amrwbenc_tarball_name="vo-amrwbenc-$vo_amrwbenc_version.tar.gz"
vo_amrwbenc_primary_url="https://deb.debian.org/debian/pool/main/v/vo-amrwbenc/vo-amrwbenc_${vo_amrwbenc_version}.orig.tar.gz"
vo_amrwbenc_fallback_url="https://downloads.sourceforge.net/project/opencore-amr/vo-amrwbenc/$vo_amrwbenc_tarball_name"
vo_amrwbenc_sha256="5652b391e0f0e296417b841b02987d3fd33e6c0af342c69542cbb016a71d9d4e"
app_id="com.mdd.agent"
app_name="MDD Agent"
version="0.1.0"
build_number="1"
architecture="amd64"
compiler="${CC-}"
cxx_compiler="${CXX-}"
output=""
go_licenses="${GO_LICENSES-}"

usage() {
	printf '%s\n' "usage: build-windows-agent.sh --output /absolute/path [--version x.y.z] [--build number] [--arch amd64] [--cc mingw-gcc] [--cxx mingw-g++]"
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--output)
		output=${2-}
		shift 2
		;;
	--version)
		version=${2-}
		shift 2
		;;
	--build)
		build_number=${2-}
		shift 2
		;;
	--arch)
		architecture=${2-}
		shift 2
		;;
	--cc)
		compiler=${2-}
		shift 2
		;;
	--cxx)
		cxx_compiler=${2-}
		shift 2
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		usage >&2
		exit 2
		;;
	esac
done

case "$output" in
/*) ;;
*)
	printf '%s\n' "--output must be an absolute path" >&2
	exit 2
	;;
esac
case ${TMPDIR-} in
"" | /tmp | /tmp/* | /var/folders/*)
	printf '%s\n' "TMPDIR must point to a task-scoped non-system temporary directory" >&2
	exit 2
	;;
esac
if [ "$architecture" != "amd64" ]; then
	printf '%s\n' "--arch currently accepts only amd64" >&2
	exit 2
fi
if ! printf '%s\n' "$version" | grep -Eq '^[0-9]+(\.[0-9]+){0,2}$'; then
	printf '%s\n' "--version must contain only numeric dot-separated components" >&2
	exit 2
fi
case "$build_number" in
"" | *[!0-9]*)
	printf '%s\n' "--build must be a positive integer" >&2
	exit 2
	;;
esac
if [ "$build_number" -lt 1 ]; then
	printf '%s\n' "--build must be a positive integer" >&2
	exit 2
fi
if [ -z "$compiler" ] || ! command -v "$compiler" >/dev/null 2>&1; then
	printf '%s\n' "--cc must name an installed MinGW-w64 compiler" >&2
	exit 2
fi
if [ -z "$cxx_compiler" ]; then
	cxx_compiler=$(printf '%s\n' "$compiler" | sed 's/gcc$/g++/')
fi
if [ -z "$cxx_compiler" ] || ! command -v "$cxx_compiler" >/dev/null 2>&1; then
	printf '%s\n' "--cxx (or derived MinGW-w64 g++) must name an installed MinGW-w64 C++ compiler" >&2
	exit 2
fi
ar_tool=$(printf '%s\n' "$compiler" | sed 's/gcc$/ar/')
ranlib_tool=$(printf '%s\n' "$compiler" | sed 's/gcc$/ranlib/')
objdump_tool=$(printf '%s\n' "$compiler" | sed 's/gcc$/objdump/')
for required_tool in "$ar_tool" "$ranlib_tool" "$objdump_tool" make; do
	if ! command -v "$required_tool" >/dev/null 2>&1; then
		printf '%s\n' "missing required Windows cross-build tool: $required_tool" >&2
		exit 2
	fi
done
if [ -z "$go_licenses" ] || [ ! -x "$go_licenses" ]; then
	printf '%s\n' "GO_LICENSES must point to the pinned go-licenses executable" >&2
	exit 2
fi
if [ -e "$output" ]; then
	printf '%s\n' "output already exists: $output" >&2
	exit 2
fi
if command -v sha256sum >/dev/null 2>&1; then
	hash_file() { sha256sum "$1"; }
elif command -v shasum >/dev/null 2>&1; then
	hash_file() { shasum -a 256 "$1"; }
else
	printf '%s\n' "sha256sum or shasum is required" >&2
	exit 2
fi

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
runtime_root=$(CDPATH='' cd -- "$script_dir/.." && pwd)
repository_root=$(CDPATH='' cd -- "$runtime_root/.." && pwd)
icon="$repository_root/agent/assets/mdd-agent.png"
serial_license="$runtime_root/licenses/go-serial-BSD-3-Clause.txt"
sms_license="$runtime_root/licenses/warthog618-sms-MIT.txt"
malgo_license="$runtime_root/licenses/malgo-Unlicense.txt"
project_license="$repository_root/LICENSE"
project_notice="$repository_root/NOTICE"
third_party_notices="$repository_root/THIRD_PARTY_LICENSES.md"
provider_root="$repository_root/providers/vowifi-go"
provider_notice="$provider_root/LICENSE-NOTICE.md"
opencore_amr_license="$provider_root/licenses/opencore-amr-LICENSE"
vo_amrwbenc_license="$provider_root/licenses/vo-amrwbenc-LICENSE"
txthinking_license="$provider_root/licenses/txthinking-socks5-LICENSE"
upstream_vowifi_license="$provider_root/upstream/vowifi-go/LICENSE"
if [ ! -f "$icon" ]; then
	printf '%s\n' "missing Agent icon: $icon" >&2
	exit 1
fi
if [ ! -f "$serial_license" ]; then
	printf '%s\n' "missing go-serial license: $serial_license" >&2
	exit 1
fi
if [ ! -f "$sms_license" ]; then
	printf '%s\n' "missing warthog618/sms license: $sms_license" >&2
	exit 1
fi
if [ ! -f "$malgo_license" ]; then
	printf '%s\n' "missing malgo license: $malgo_license" >&2
	exit 1
fi
for legal_file in "$project_license" "$project_notice" "$third_party_notices" "$provider_notice" "$opencore_amr_license" "$vo_amrwbenc_license" "$txthinking_license" "$upstream_vowifi_license"; do
	if [ ! -f "$legal_file" ]; then
		printf '%s\n' "missing project legal file: $legal_file" >&2
		exit 1
	fi
done

staging=$(mktemp -d "$TMPDIR/mdd-agent-windows.XXXXXX")
trap 'rm -rf "$staging"' EXIT HUP INT TERM
payload="$staging/MDD-Agent-Windows-$architecture"
mkdir -p "$payload"

usbipd_msi_staging="$staging/$usbipd_msi_name"
if [ -n "${USBIPD_WIN_MSI-}" ]; then
	case "$USBIPD_WIN_MSI" in
	/*) ;;
	*)
		printf '%s\n' "USBIPD_WIN_MSI must be an absolute path" >&2
		exit 2
		;;
	esac
	cp "$USBIPD_WIN_MSI" "$usbipd_msi_staging"
else
	curl -fL --retry 2 --connect-timeout 20 -o "$usbipd_msi_staging" "$usbipd_msi_url"
fi
if [ "$(hash_file "$usbipd_msi_staging" | awk '{print $1}')" != "$usbipd_msi_sha256" ]; then
	printf '%s\n' "pinned usbipd-win MSI hash mismatch" >&2
	exit 1
fi
install -m 0644 "$usbipd_msi_staging" "$payload/$usbipd_msi_name"

: "${GOCACHE:=$TMPDIR/go-cache}"
: "${GOMODCACHE:=$TMPDIR/go-mod-cache}"
: "${GOTMPDIR:=$TMPDIR/go-tmp}"
export GOCACHE GOMODCACHE GOTMPDIR
mkdir -p "$GOCACHE" "$GOMODCACHE" "$GOTMPDIR"

fetch_pinned_tarball() {
	override_path=$1
	dest_path=$2
	primary_url=$3
	fallback_url=$4
	expected_sha=$5
	label=$6
	if [ -n "$override_path" ]; then
		case "$override_path" in
		/*) ;;
		*)
			printf '%s\n' "$label override must be an absolute path" >&2
			exit 2
			;;
		esac
		cp "$override_path" "$dest_path"
	else
		if ! curl -fL --retry 2 --connect-timeout 20 -o "$dest_path" "$primary_url"; then
			curl -fL --retry 2 --connect-timeout 20 -o "$dest_path" "$fallback_url"
		fi
	fi
	actual_sha=$(hash_file "$dest_path" | awk '{print $1}')
	if [ "$actual_sha" != "$expected_sha" ]; then
		printf '%s\n' "pinned $label hash mismatch: got $actual_sha want $expected_sha" >&2
		exit 1
	fi
}

verify_windows_system_dlls() {
	pe_file=$1
	bad_dlls=$("$objdump_tool" -p "$pe_file" | awk '/DLL Name:/ {print tolower($3)}' | sort -u | grep -Ev '^(kernel32|msvcrt|ucrtbase|ws2_32|advapi32|user32|ntdll|iphlpapi|crypt32|secur32|winmm|ole32|shell32|rpcrt4|dnsapi|bcrypt|ncrypt|netapi32|winscard|cfgmgr32|setupapi|powrprof|shlwapi|psapi|gdi32|opengl32|imm32|comdlg32|comctl32|dwmapi|uxtheme|oleaut32|version|winspool|api-ms-win-.*)\.dll$' || true)
	if [ -n "$bad_dlls" ]; then
		printf 'unexpected non-system DLL dependencies in %s:\n%s\n' "$pe_file" "$bad_dlls" >&2
		exit 1
	fi
}

opencore_amr_staging="$staging/$opencore_amr_tarball_name"
fetch_pinned_tarball "${OPENCORE_AMR_TARBALL-}" "$opencore_amr_staging" "$opencore_amr_primary_url" "$opencore_amr_fallback_url" "$opencore_amr_sha256" "$opencore_amr_tarball_name"
vo_amrwbenc_staging="$staging/$vo_amrwbenc_tarball_name"
fetch_pinned_tarball "${VO_AMRWBENC_TARBALL-}" "$vo_amrwbenc_staging" "$vo_amrwbenc_primary_url" "$vo_amrwbenc_fallback_url" "$vo_amrwbenc_sha256" "$vo_amrwbenc_tarball_name"

amr_prefix="$staging/amr-prefix"
amr_src="$staging/amr-src"
mkdir -p "$amr_prefix" "$amr_src"
tar -xzf "$opencore_amr_staging" -C "$amr_src"
tar -xzf "$vo_amrwbenc_staging" -C "$amr_src"
build_jobs=$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 2)
(
	cd "$amr_src/opencore-amr-$opencore_amr_version"
	CC="$compiler" CXX="$cxx_compiler" AR="$ar_tool" RANLIB="$ranlib_tool" \
		CFLAGS="-O2" CXXFLAGS="-O2" \
		./configure --host=x86_64-w64-mingw32 --prefix="$amr_prefix" --enable-static --disable-shared >/dev/null
	make -j"$build_jobs" >/dev/null
	make install >/dev/null
)
(
	cd "$amr_src/vo-amrwbenc-$vo_amrwbenc_version"
	CC="$compiler" CXX="$cxx_compiler" AR="$ar_tool" RANLIB="$ranlib_tool" \
		CFLAGS="-O2" \
		./configure --host=x86_64-w64-mingw32 --prefix="$amr_prefix" --enable-static --disable-shared >/dev/null
	make -j"$build_jobs" >/dev/null
	make install >/dev/null
)

source_revision=$(git -C "$repository_root" rev-parse HEAD)
source_state=clean
if [ -n "$(git -C "$repository_root" status --porcelain -- go-runtime providers/vowifi-go)" ]; then
	source_state=dirty
fi

(
	cd "$runtime_root"
	CGO_ENABLED=0 GOOS=windows GOARCH="$architecture" go build -tags="$windows_usbip_tags" \
		-trimpath -ldflags='-s -w' -o "$payload/mdd-agent.exe" ./cmd/mdd-agent
	# The headless service intentionally links sing-box: it owns the SM-DP+
	# proxy bridge for accepted eSIM downloads so quitting the GUI never severs
	# the proxy path (H7). GUI/audio stacks and AGPL vowifi-go stay excluded.
	if CGO_ENABLED=0 GOOS=windows GOARCH="$architecture" go list -deps -tags="$windows_usbip_tags" ./cmd/mdd-agent | grep -Eq 'github\.com/gen2brain/malgo|fyne\.io/fyne/v2|github\.com/jchv/go-webview2|github\.com/lovitus/mdd-sim-gateway/providers/vowifi-go|github\.com/boa-z/vowifi-go'; then
		printf '%s\n' "CGO_ENABLED=0 mdd-agent.exe unexpectedly depends on malgo, Fyne, go-webview2, or vowifi-go" >&2
		exit 1
	fi
	if ! CGO_ENABLED=0 GOOS=windows GOARCH="$architecture" go list -deps -tags="$windows_usbip_tags" ./cmd/mdd-agent | grep -Fxq 'github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy'; then
		printf '%s\n' "CGO_ENABLED=0 mdd-agent.exe is missing the service-owned SM-DP+ proxy bridge" >&2
		exit 1
	fi
	if CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" CC="$compiler" go list -deps -tags="gui,$windows_usbip_tags" ./cmd/mdd-agent | grep -Eq 'github\.com/lovitus/mdd-sim-gateway/providers/vowifi-go|github\.com/boa-z/vowifi-go'; then
		printf '%s\n' "Windows GUI build unexpectedly imports AGPL vowifi-go across process boundary" >&2
		exit 1
	fi
	if ! CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" CC="$compiler" go list -deps -tags="gui,$windows_usbip_tags" ./cmd/mdd-agent | grep -Fxq 'github.com/gen2brain/malgo'; then
		printf '%s\n' "Windows GUI build is missing malgo WASAPI audio dependency" >&2
		exit 1
	fi
)
(
	cd "$repository_root/agent/call-audio-helper"
	GOWORK=off CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" CC="$compiler" \
		go build -trimpath -ldflags='-s -w' -o "$payload/mdd-call-audio-helper.exe" .
)
winpthread_flags=""
winpthread_a=$("$compiler" -print-file-name=libwinpthread.a 2>/dev/null || true)
case "$winpthread_a" in
/*/*.a) winpthread_flags="-Wl,-Bstatic -lwinpthread -Wl,-Bdynamic" ;;
esac
(
	cd "$provider_root"
	GOWORK=off CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" \
		CC="$compiler" CXX="$cxx_compiler" \
		CGO_CFLAGS="-I$amr_prefix/include" \
		CGO_LDFLAGS="-L$amr_prefix/lib" \
		go build -trimpath \
		-ldflags="-s -w -extld $cxx_compiler -extldflags '-static-libgcc -static-libstdc++ $winpthread_flags'" \
		-o "$payload/mdd-local-vowifi-helper.exe" ./cmd/mdd-local-vowifi-helper
)
verify_windows_system_dlls "$payload/mdd-local-vowifi-helper.exe"
verify_windows_system_dlls "$payload/mdd-call-audio-helper.exe"
cp "$payload/mdd-agent.exe" "$staging/mdd-agent-gui.exe"

(
	cd "$staging"
	GOBIN="$staging/fyne-tools" GOWORK=off go install "fyne.io/tools/cmd/fyne@$fyne_tools_version"
	CC="$compiler" "$staging/fyne-tools/fyne" package \
		--target windows \
		--executable "$staging/mdd-agent-gui.exe" \
		--source-dir "$runtime_root/cmd/mdd-agent" \
		--tags "gui,$windows_usbip_tags" \
		--name "$app_name" \
		--icon "$icon" \
		--app-id "$app_id" \
		--app-version "$version" \
		--app-build "$build_number" \
		--release
)
packaged_gui="$staging/$app_name.exe"
if [ ! -f "$packaged_gui" ]; then
	packaged_gui="$staging/mdd-agent-gui.exe"
fi
if [ ! -f "$packaged_gui" ]; then
	printf '%s\n' "Fyne did not produce the Windows GUI executable" >&2
	exit 1
fi
mv "$packaged_gui" "$payload/$app_name.exe"
verify_windows_system_dlls "$payload/$app_name.exe"
mkdir -p "$payload/THIRD-PARTY-LICENSES"
install -m 0644 "$project_license" "$payload/LICENSE"
install -m 0644 "$project_notice" "$payload/NOTICE"
install -m 0644 "$third_party_notices" "$payload/THIRD_PARTY_LICENSES.md"
cp "$serial_license" "$payload/THIRD-PARTY-LICENSES/go-serial-BSD-3-Clause.txt"
cp "$sms_license" "$payload/THIRD-PARTY-LICENSES/warthog618-sms-MIT.txt"
cp "$malgo_license" "$payload/THIRD-PARTY-LICENSES/malgo-Unlicense.txt"
cp "$runtime_root"/licenses/sagernet-*-GPL-3.0-or-later.txt "$payload/THIRD-PARTY-LICENSES/"
cp "$project_license" "$payload/THIRD-PARTY-LICENSES/usbipd-win-GPL-3.0-only.txt"
install -m 0644 "$provider_notice" "$payload/THIRD-PARTY-LICENSES/vowifi-helper-LICENSE-NOTICE.md"
install -m 0644 "$upstream_vowifi_license" "$payload/THIRD-PARTY-LICENSES/vowifi-helper-AGPL-3.0-only.txt"
install -m 0644 "$opencore_amr_license" "$payload/THIRD-PARTY-LICENSES/opencore-amr-Apache-2.0.txt"
install -m 0644 "$vo_amrwbenc_license" "$payload/THIRD-PARTY-LICENSES/vo-amrwbenc-Apache-2.0.txt"
if cmp -s "$payload/THIRD-PARTY-LICENSES/opencore-amr-Apache-2.0.txt" "$payload/THIRD-PARTY-LICENSES/vo-amrwbenc-Apache-2.0.txt"; then
	printf '%s\n' "vo-amrwbenc notice must not duplicate opencore-amr license file" >&2
	exit 1
fi
install -m 0644 "$txthinking_license" "$payload/THIRD-PARTY-LICENSES/txthinking-socks5-MIT.txt"
printf '%s\n' \
	"usbipd-win 5.3.0 corresponding source" \
	"Repository: https://github.com/dorssel/usbipd-win" \
	"Tag: v5.3.0" \
	"Commit: aa3db8b82c4cb5071fd31bc54211606c70886912" \
	"Packaged binary: $usbipd_msi_name" \
	"Binary SHA-256: $usbipd_msi_sha256" \
	>"$payload/THIRD-PARTY-LICENSES/USBIPD-WIN-SOURCE.txt"

sing_usbip_root=$(cd "$runtime_root" && GOOS=windows GOARCH="$architecture" go list -m -f '{{.Dir}}' github.com/sagernet/sing-usbip)
driver_licenses="$payload/THIRD-PARTY-LICENSES/sing-usbip-windows-drivers"
mkdir -p "$driver_licenses"
install -m 0644 "$sing_usbip_root/internal/usbipvhci/assets/LICENSE.txt" \
	"$driver_licenses/usbip-win2-BSD-2-Clause.txt"
for license_file in "$sing_usbip_root"/internal/vboxusb/assets/"$architecture"/*.license; do
	install -m 0644 "$license_file" "$driver_licenses/$(basename "$license_file")"
done

(
	cd "$runtime_root"
	CGO_ENABLED=0 GOOS=windows GOARCH="$architecture" GOFLAGS="-tags=$windows_usbip_tags" \
		"$go_licenses" save ./cmd/mdd-agent \
		--ignore github.com/lovitus/mdd-sim-gateway/go-runtime \
		--ignore github.com/sagernet/fswatch \
		--ignore github.com/sagernet/sing \
		--ignore github.com/sagernet/sing-box \
		--ignore github.com/sagernet/sing-mux \
		--ignore github.com/sagernet/sing-shadowsocks \
		--ignore github.com/sagernet/sing-shadowsocks2 \
		--ignore github.com/sagernet/sing-tun \
		--ignore github.com/sagernet/sing-usbip \
		--ignore github.com/sagernet/sing-vmess \
		--save_path "$payload/THIRD-PARTY-LICENSES/go-cli"
	CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" CC="$compiler" GOFLAGS="-tags=gui,$windows_usbip_tags" \
		"$go_licenses" save ./cmd/mdd-agent \
		--ignore github.com/lovitus/mdd-sim-gateway/go-runtime \
		--ignore github.com/sagernet/fswatch \
		--ignore github.com/sagernet/sing \
		--ignore github.com/sagernet/sing-box \
		--ignore github.com/sagernet/sing-mux \
		--ignore github.com/sagernet/sing-shadowsocks \
		--ignore github.com/sagernet/sing-shadowsocks2 \
		--ignore github.com/sagernet/sing-tun \
		--ignore github.com/sagernet/sing-usbip \
		--ignore github.com/sagernet/sing-vmess \
		--save_path "$payload/THIRD-PARTY-LICENSES/go-gui"
)
(
	cd "$repository_root/agent/call-audio-helper"
	GOWORK=off CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" CC="$compiler" GOFLAGS= \
		"$go_licenses" save . \
		--ignore mdd-call-audio-helper \
		--save_path "$payload/THIRD-PARTY-LICENSES/go-audio-helper"
)
(
	cd "$provider_root"
	GOWORK=off CGO_ENABLED=1 GOOS=windows GOARCH="$architecture" \
		CC="$compiler" CXX="$cxx_compiler" \
		CGO_CFLAGS="-I$amr_prefix/include" \
		CGO_LDFLAGS="-L$amr_prefix/lib" \
		GOFLAGS= \
		"$go_licenses" save ./cmd/mdd-local-vowifi-helper \
		--ignore github.com/lovitus/mdd-sim-gateway \
		--ignore github.com/boa-z/vowifi-go \
		--ignore github.com/sagernet/fswatch \
		--ignore github.com/sagernet/sing \
		--ignore github.com/sagernet/sing-box \
		--ignore github.com/sagernet/sing-mux \
		--ignore github.com/sagernet/sing-shadowsocks \
		--ignore github.com/sagernet/sing-shadowsocks2 \
		--ignore github.com/sagernet/sing-tun \
		--ignore github.com/sagernet/sing-usbip \
		--ignore github.com/sagernet/sing-vmess \
		--save_path "$payload/THIRD-PARTY-LICENSES/go-local-vowifi-helper"
)

stage_vowifi_corresponding_source() {
	target_stage="$1"
	target_root="$target_stage/mdd-local-vowifi-source"
	rm -rf "$target_stage"
	mkdir -p "$target_root/third_party_tarballs"
	# M6: Stage strictly from the exact tracked Git commit (never workspace-only/ignored files).
	git -C "$repository_root" archive --format=tar HEAD \
		LICENSE NOTICE THIRD_PARTY_LICENSES.md providers/vowifi-go go-runtime \
		| tar -C "$target_root" -xf -
	install -m 0644 "$opencore_amr_staging" "$target_root/third_party_tarballs/$opencore_amr_tarball_name"
	install -m 0644 "$vo_amrwbenc_staging" "$target_root/third_party_tarballs/$vo_amrwbenc_tarball_name"
	cat <<'EOF' >"$target_root/BUILD-SOURCE.sh"
#!/bin/sh
set -eu
script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
out_bin="${1:-$script_dir/mdd-local-vowifi-helper.exe}"
compiler="${CC:-x86_64-w64-mingw32-gcc}"
cxx="${CXX:-$(printf '%s\n' "$compiler" | sed 's/gcc$/g++/')}"
ar_tool=$(printf '%s\n' "$compiler" | sed 's/gcc$/ar/')
ranlib_tool=$(printf '%s\n' "$compiler" | sed 's/gcc$/ranlib/')
work=$(mktemp -d "${TMPDIR:-/tmp}/mdd-vowifi-src-build.XXXXXX")
trap 'rm -rf "$work"' EXIT HUP INT TERM
prefix="$work/amr-prefix"
mkdir -p "$prefix" "$work/src"
tar -xzf "$script_dir/third_party_tarballs/opencore-amr-0.1.6.tar.gz" -C "$work/src"
tar -xzf "$script_dir/third_party_tarballs/vo-amrwbenc-0.1.3.tar.gz" -C "$work/src"
jobs=$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 2)
(
	cd "$work/src/opencore-amr-0.1.6"
	CC="$compiler" CXX="$cxx" AR="$ar_tool" RANLIB="$ranlib_tool" CFLAGS="-O2" CXXFLAGS="-O2" \
		./configure --host=x86_64-w64-mingw32 --prefix="$prefix" --enable-static --disable-shared >/dev/null
	make -j"$jobs" >/dev/null
	make install >/dev/null
)
(
	cd "$work/src/vo-amrwbenc-0.1.3"
	CC="$compiler" CXX="$cxx" AR="$ar_tool" RANLIB="$ranlib_tool" CFLAGS="-O2" \
		./configure --host=x86_64-w64-mingw32 --prefix="$prefix" --enable-static --disable-shared >/dev/null
	make -j"$jobs" >/dev/null
	make install >/dev/null
)
winpthread_flags=""
winpthread_a=$("$compiler" -print-file-name=libwinpthread.a 2>/dev/null || true)
case "$winpthread_a" in
/*/*.a) winpthread_flags="-Wl,-Bstatic -lwinpthread -Wl,-Bdynamic" ;;
esac
cd "$script_dir/providers/vowifi-go"
GOWORK=off CGO_ENABLED=1 GOOS=windows GOARCH=amd64 \
	CC="$compiler" CXX="$cxx" \
	CGO_CFLAGS="-I$prefix/include" \
	CGO_LDFLAGS="-L$prefix/lib" \
	go build -trimpath \
	-ldflags="-s -w -extld $cxx -extldflags '-static-libgcc -static-libstdc++ $winpthread_flags'" \
	-o "$out_bin" ./cmd/mdd-local-vowifi-helper
printf 'built %s\n' "$out_bin"
EOF
	chmod 0755 "$target_root/BUILD-SOURCE.sh"
}

source_date_epoch="${SOURCE_DATE_EPOCH:-$(git -C "$repository_root" log -1 --format=%ct HEAD 2>/dev/null || printf '0')}"
pack_deterministic_tar_gz() {
	src_parent="$1"
	src_name="$2"
	out_tgz="$3"
	# M6: Explicitly normalize directory (0755) and file (0755 if executable else 0644)
	# modes independent of host umask while preserving Git executable bits.
	find "$src_parent/$src_name" -type d -exec chmod 0755 {} +
	find "$src_parent/$src_name" -type f -perm -0100 -exec chmod 0755 {} +
	find "$src_parent/$src_name" -type f ! -perm -0100 -exec chmod 0644 {} +
	if tar --version 2>/dev/null | grep -qi 'gnu tar'; then
		LC_ALL=C tar -C "$src_parent" \
			--sort=name \
			--mtime="@$source_date_epoch" \
			--owner=0 \
			--group=0 \
			--numeric-owner \
			--format=gnu \
			-cf - "$src_name" | gzip -n >"$out_tgz"
	else
		python3 - "$src_parent" "$src_name" "$out_tgz" "$source_date_epoch" <<'PYEOF'
import gzip, os, stat, sys, tarfile
src_parent, src_name, out_tgz, epoch = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
root = os.path.join(src_parent, src_name)
entries = []
for dirpath, dirnames, filenames in os.walk(root):
    dirnames.sort()
    filenames.sort()
    entries.append(dirpath)
    for fn in filenames:
        entries.append(os.path.join(dirpath, fn))
with open(out_tgz, "wb") as raw_out:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw_out, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as tf:
            for full in entries:
                rel = os.path.relpath(full, src_parent).replace(os.sep, "/")
                ti = tf.gettarinfo(full, arcname=rel)
                ti.uid = 0
                ti.gid = 0
                ti.uname = ""
                ti.gname = ""
                ti.mtime = epoch
                if ti.isdir():
                    ti.mode = 0o755
                elif ti.isfile():
                    ti.mode = 0o755 if (ti.mode & stat.S_IXUSR) else 0o644
                if ti.isfile():
                    with open(full, "rb") as f:
                        tf.addfile(ti, f)
                else:
                    tf.addfile(ti)
PYEOF
	fi
}
vowifi_src_stage="$staging/vowifi-source"
vowifi_src_stage_repro="$staging/vowifi-source-repro"
(
	umask 0022
	stage_vowifi_corresponding_source "$vowifi_src_stage"
)
pack_deterministic_tar_gz "$vowifi_src_stage" mdd-local-vowifi-source "$payload/mdd-local-vowifi-source.tar.gz"
# M6: Verify true reproducibility across independently staged directories built
# under distinct umasks (0022 vs 0077) and distinct filesystem timestamps.
(
	umask 0077
	stage_vowifi_corresponding_source "$vowifi_src_stage_repro"
	TZ=UTC touch -t 202501010000 "$vowifi_src_stage_repro/mdd-local-vowifi-source" "$vowifi_src_stage_repro/mdd-local-vowifi-source/BUILD-SOURCE.sh"
)
pack_deterministic_tar_gz "$vowifi_src_stage_repro" mdd-local-vowifi-source "$staging/mdd-local-vowifi-source.repro.tar.gz"
cmp -s "$payload/mdd-local-vowifi-source.tar.gz" "$staging/mdd-local-vowifi-source.repro.tar.gz" || {
	echo "corresponding-source archive failed deterministic reproducibility check across distinct umasks/timestamps" >&2
	exit 1
}
rm -rf "$vowifi_src_stage_repro" "$staging/mdd-local-vowifi-source.repro.tar.gz"

printf '%s\n' \
	"MDD Go Agent Windows development candidate" \
	"" \
	"The package contains the Agent service, tray GUI, and isolated helper boundaries:" \
	"  mdd-agent.exe  service and CLI" \
	"  MDD Agent.exe  tray GUI, local eSIM/VoWiFi/notification workspace, and Windows service management" \
	"  mdd-call-audio-helper.exe  exact-modem UAC audio boundary" \
	"  mdd-local-vowifi-helper.exe  isolated AGPL-3.0 client-local VoWiFi engine (statically linked AMR-WB/AMR-NB/G.711)" \
	"  mdd-local-vowifi-source.tar.gz  complete corresponding source and BUILD-SOURCE.sh for mdd-local-vowifi-helper.exe" \
	"" \
	"First install: place this complete directory at a persistent path, then use config setup -config ABSOLUTE_PATH." \
	"Setup accepts the Core URL and administrator login, or the Web Security/Add Agent enrollment package." \
	"From an elevated terminal use service-install -config ABSOLUTE_PATH, then service-start with that same path." \
	"Existing service upgrade: use the included install-windows-agent.ps1 Preflight/Install with the existing config." \
	"Keep config/state and user switches. See MODEM_AGENT.md; do not start a second hardware owner." \
	"The GUI always registers the sibling mdd-agent.exe, never itself, as the service executable." \
	"" \
	"The default is PC/SC-only. On Windows, modem_enabled=true adds read-only MBN facts and" \
	"exclusive AT ownership plus typed call, verified hangup, PCM and SMS operations. Raw AT," \
	"DTMF and general APDU operations are not exposed. modem_sim_apdu_enabled=true separately" \
	"enables only ICCID-fenced typed USIM/ISIM AKA on that same exclusive owner." \
	"Configured SIM PIN1 recovery is ICCID-fenced, retry-count protected and never auto-retries" \
	"a failed or uncertain credential attempt; PUK/PIN2/network locks remain manual." \
	"" \
	"Whole-Modem raw mode is opt-in and configured per exact ICCID+IMEI in the MDD Web console." \
	"A Windows/Linux source Agent exports the complete USB parent through the authenticated Core" \
	"WSS; a separate service-host Agent imports it and then exposes it through the ordinary MDD" \
	"Modem adapter, so every function supported by that adapter remains available. Windows uses" \
	"sing-usbip with the externally managed usbipd-win VBoxUSB driver and never installs or upgrades it." \
	"Elevated Agent installation keeps the pinned usbipd-win CLI and signed driver, disables its TCP" \
	"server, and registers MDD Agent as the only user-mode auto-start service. VBoxUSBMon remains its" \
	"kernel driver dependency; forced binding changes only through the local Agent CLI or GUI." \
	"The exact signed usbipd-win 5.3.0 x64 MSI is included; service-install verifies its SHA-256 and" \
	"installs it only when usbipd-win is absent, after the persistent port-3240 guard is in place." \
	"PC/SC/eSIM reader routing is unchanged." \
	>"$payload/README.txt"

printf '%s\n' \
	"version=$version" \
	"build=$build_number" \
	"architecture=$architecture" \
	"source_revision=$source_revision" \
	"source_tree=$source_state" \
	"source_tree_hash=$(git -C "$repository_root" rev-parse HEAD^{tree})" \
	"fyne_runtime=v2.8.1" \
	"fyne_tools=$fyne_tools_version" \
	"go_serial=v1.8.0" \
	"warthog618_sms=v0.3.0" \
	"malgo=v0.11.26" \
	"opencore_amr=$opencore_amr_version" \
	"vo_amrwbenc=$vo_amrwbenc_version" \
	"signing=unsigned-development" \
	>"$payload/BUILD.txt"

cp "$script_dir/install-windows-agent.ps1" "$payload/"
cp "$repository_root/agent/MODEM_AGENT.md" "$payload/"

(
	cd "$payload"
	find . -type f -print | LC_ALL=C sort | while IFS= read -r file; do
		hash_file "$file"
	done >"$staging/SHA256SUMS"
)
mv "$staging/SHA256SUMS" "$payload/SHA256SUMS"

mkdir -p "$(dirname -- "$output")"
mv "$payload" "$output"
trap - EXIT HUP INT TERM
printf '%s\n' "created $output"
