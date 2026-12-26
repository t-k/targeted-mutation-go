package campaign

import "strconv"

// Keep the original /tmp open while mounting over it. Reattach only the
// top-level directories needed by the workspace, toolchain and campaign
// (including traces written back to the parent). Close fd 9 before exec.
// A failed bind must undo the entire mount before running the test.
const linuxPrivateTmp = `{
private_tmp() {
    [ ! -L /tmp ] || return 1
    saved_ifs=$IFS
    IFS=:
    set -f
    set -- "$@" $PATH
    set +f
    IFS=$saved_ifs
    mount -t tmpfs -o mode=1777,nosuid,nodev tmpfs /tmp || return 1
    for p in "$PWD" "$@" "$0" "$GOWORK" "$GOENV" "$XDG_CACHE_HOME" "$TMT_GO_TRACE" "$TMT_GO_SOURCE_WITNESS_OUTPUT" "$TMPDIR" "$GOTMPDIR" "$GOCACHE" "$GOMODCACHE" "$GOROOT" "$GOPATH" "$HOME"; do
        case "$p" in
            -*=/tmp|-*=/tmp/*) p=${p#*=} ;;
        esac
        case "$p" in
            /tmp) d= ;;
            /tmp/*)
                p=${p#/tmp/}
                while [ "${p#/}" != "$p" ]; do p=${p#/}; done
                d=${p%%/*} ;;
            *) continue ;;
        esac
        case "$d" in
            ''|.|..) umount -l /tmp || exit 1; return 1 ;;
        esac
        [ -d "/tmp/$d" ] && continue
        src="/proc/self/fd/9/$d"
        [ -e "$src" ] || continue
        if [ ! -d "$src" ] || ! mkdir "/tmp/$d" || ! mount --no-canonicalize --rbind "$src" "/tmp/$d"; then
            umount -l /tmp || exit 1
            return 1
        fi
    done
    case "$PWD" in
        /tmp|/tmp/*)
            if ! cd -P -- "$PWD"; then
                umount -l /tmp || exit 1
                return 1
            fi ;;
    esac
    return 0
}
private_tmp "$@" 9</tmp 2>/dev/null`

func linuxNetworkNoneArgs(unsharePath string, uid, gid int, mapBack, privateTmp bool, path string, args []string) []string {
	return linuxNamespaceArgs(unsharePath, uid, gid, mapBack, privateTmp, false, path, args)
}

func linuxNamespaceArgs(unsharePath string, uid, gid int, mapBack, privateTmp, probe bool, path string, args []string) []string {
	wrapped := []string{"--user", "--map-root-user", "--net"}
	script := `ip link set lo up && `
	if privateTmp {
		wrapped = append(wrapped, "--mount")
		script += linuxPrivateTmp
		if !probe {
			script += " || :"
		}
		script += "; } && "
	}
	// Both unshare calls exec in place, preserving the process group leader.
	argv0 := "sh"
	if mapBack {
		argv0 = unsharePath
		script += `exec "$0" --user --map-user=` + strconv.Itoa(uid) + ` --map-group=` + strconv.Itoa(gid) + ` -- "$@"`
	} else {
		script += `exec "$@"`
	}
	wrapped = append(wrapped, "--", "sh", "-c", script, argv0, path)
	return append(wrapped, args...)
}
