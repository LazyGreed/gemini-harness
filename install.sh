#!/bin/sh
# Install or upgrade the Gemini Harness executable from the latest GitHub
# release. Uses only curl, a SHA-256 tool, and POSIX shell utilities.
#
#   curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
#
# Set GEMINI_HARNESS_INSTALL_DIR to choose another directory (default
# ${HOME}/.local/bin). No sudo and no dependency installation.
set -eu

REPO="LazyGreed/gemini-harness"
BASE_URL="https://github.com/${REPO}/releases/latest/download"
BIN_NAME="gemini-harness"

say() { printf '%s\n' "$*"; }
fail() {
	printf 'install.sh: %s\n' "$*" >&2
	exit 1
}

case "$(uname -s)" in
Linux) ;;
*) fail "unsupported operating system '$(uname -s)'; Linux is required" ;;
esac

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) fail "unsupported architecture '$(uname -m)'; Linux amd64 or arm64 is required" ;;
esac

asset="${BIN_NAME}_linux_${arch}"
if [ -n "${GEMINI_HARNESS_INSTALL_DIR:-}" ]; then
	dest_dir=$GEMINI_HARNESS_INSTALL_DIR
	case "$dest_dir" in
	'~' | '~/'*)
		[ -n "${HOME:-}" ] || fail "HOME is not set; set GEMINI_HARNESS_INSTALL_DIR to an absolute path"
		case "$dest_dir" in
		'~') dest_dir=$HOME ;;
		*) dest_dir="${HOME}/${dest_dir#\~/}" ;;
		esac
		;;
	esac
elif [ -n "${HOME:-}" ]; then
	dest_dir="${HOME}/.local/bin"
else
	fail "HOME is not set; set GEMINI_HARNESS_INSTALL_DIR"
fi
[ -n "$dest_dir" ] || fail "HOME is not set; set GEMINI_HARNESS_INSTALL_DIR"

if [ -d "$dest_dir" ]; then
	created=0
else
	mkdir -p -- "$dest_dir" || fail "cannot create ${dest_dir}"
	created=1
fi
# Resolve symlinks so the ownership and mode checks apply to the real directory.
dest_dir=$(cd -- "$dest_dir" && pwd -P) || fail "cannot resolve ${dest_dir}"
# A directory just created by mkdir -p inherits the umask (often 0775); tighten it.
[ "$created" = 0 ] || chmod go-w -- "$dest_dir" || fail "cannot restrict permissions on ${dest_dir}"
dest="${dest_dir}/${BIN_NAME}"

dest_owner=$(ls -ld -- "$dest_dir" | awk '{print $3}')
[ "$dest_owner" = "$(id -un)" ] ||
	fail "${dest_dir} must be owned by the current user; chown it or set GEMINI_HARNESS_INSTALL_DIR"
dest_group=$(ls -ld -- "$dest_dir" | awk '{print $4}')
dest_mode=$(ls -ld -- "$dest_dir" | awk '{print $1}')
case "$dest_mode" in
????????w*)
	fail "${dest_dir} must not be writable by other (use chmod o-w ${dest_dir})"
	;;
?????w*)
	is_private_group=0
	if [ "$dest_group" = "$dest_owner" ]; then
		members=""
		if command -v getent >/dev/null 2>&1; then
			members=$(getent group "$dest_group" 2>/dev/null | awk -F: '{print $4}' || true)
		elif [ -r /etc/group ]; then
			members=$(awk -F: -v g="$dest_group" '$1 == g {print $4; exit}' /etc/group)
		fi
		case "$members" in
		"" | "$dest_owner") is_private_group=1 ;;
		esac
	fi
	[ "$is_private_group" = 1 ] ||
		fail "${dest_dir} must not be writable by group '${dest_group}' (use chmod g-w ${dest_dir})"
	;;
esac
[ ! -L "$dest" ] || fail "refusing to replace symlink ${dest}; remove it or set GEMINI_HARNESS_INSTALL_DIR"
[ ! -d "$dest" ] || fail "refusing to replace directory ${dest}; remove it or set GEMINI_HARNESS_INSTALL_DIR"

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/gemini-harness-install.XXXXXX") ||
	fail "cannot create a temporary directory"
staged=""
cleanup() {
	[ -z "$staged" ] || rm -f -- "$staged"
	rm -rf -- "$tmp_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

download() {
	url=$1
	out=$2
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 \
		--retry 2 --retry-delay 1 -o "$out" "$url" ||
		fail "download failed: ${url}"
	[ -s "$out" ] || fail "download was empty: ${url}"
}

sha256_file() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$1" | awk '{print $NF}'
	else
		fail "no SHA-256 tool found (need sha256sum, shasum, or openssl)"
	fi
}

download "${BASE_URL}/SHA256SUMS" "${tmp_dir}/SHA256SUMS"
expected=$(awk -v want="$asset" '
	{
		name = $2
		sub(/^\*/, "", name)
		if (name == want) { print $1; exit }
	}
' "${tmp_dir}/SHA256SUMS")
[ -n "$expected" ] || fail "SHA256SUMS has no entry for ${asset}"
case "$expected" in
*[!0-9a-fA-F]*) fail "malformed digest for ${asset} in SHA256SUMS" ;;
esac
[ "${#expected}" -eq 64 ] || fail "malformed digest for ${asset} in SHA256SUMS"
expected=$(printf '%s' "$expected" | tr 'A-F' 'a-f')

download "${BASE_URL}/${asset}" "${tmp_dir}/${asset}"
actual=$(sha256_file "${tmp_dir}/${asset}" | tr 'A-F' 'a-f')
[ "$actual" = "$expected" ] ||
	fail "checksum mismatch for ${asset} (expected ${expected}, got ${actual})"

[ ! -L "$dest" ] || fail "refusing to replace symlink ${dest}"
[ ! -d "$dest" ] || fail "refusing to replace directory ${dest}"
staged=$(mktemp "${dest_dir}/.${BIN_NAME}.XXXXXX") ||
	fail "cannot create a staging file in ${dest_dir}"
cp -- "${tmp_dir}/${asset}" "$staged" || fail "cannot stage the executable in ${dest_dir}"
chmod 0755 -- "$staged" || fail "cannot mark the staged executable as executable"
mv -f -- "$staged" "$dest" || fail "cannot install ${dest}"
staged=""

say "Installed ${BIN_NAME} to ${dest}"

case ":${PATH:-}:" in
*":${dest_dir}:"*)
	found=$(command -v "$BIN_NAME" 2>/dev/null || true)
	if [ -n "$found" ] && [ "$found" != "$dest" ]; then
		say "Warning: ${found} appears earlier in PATH and shadows ${dest}" >&2
	fi
	;;
*)
	say "Add ${dest_dir} to PATH, for example:"
	say "  export PATH=\"${dest_dir}:\$PATH\""
	;;
esac
