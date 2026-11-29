package fake

// The apt fakes share the test package files with pacman. Names ending in
// :native are unqualified in those files; foreign instances keep their suffix.
const aptScript = `#!/bin/sh
set -eu
dir=%DIR%
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >> "$dir/log"
touch "$dir/pkgs" "$dir/deps" "$dir/requires"
case $tool in
  dpkg) echo amd64; exit 0 ;;
  dpkg-query)
    while read -r p; do
      arch=amd64
      case $p in *:*) arch=${p#*:} ;; esac
      printf '%s\t%s\tii \n' "${p%%:*}" "$arch"
    done < "$dir/pkgs"
    exit 0 ;;
esac
if [ -f "$dir/fail" ] && grep -qx "$tool" "$dir/fail"; then exit 1; fi
simulate=0
yes=0
marks=
while [ "$#" -gt 0 ]; do
  case $1 in
    -s) simulate=1; shift ;;
    -y) yes=1; shift ;;
    -f) marks=$2; shift 2 ;;
    -o)
      case $2 in Dir::State::extended_states=*) marks=${2#*=} ;; esac
      shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
op=$1
shift
if [ "${1:-}" = -- ]; then shift; fi
drop() {
  awk -v name="$1" '$0 != name' "$dir/$2" > "$dir/$2.tmp"
  mv "$dir/$2.tmp" "$dir/$2"
}
required() {
  while read -r p d; do
    if grep -qxF "$p" "$dir/pkgs"; then echo "$d"; fi
  done < "$dir/requires"
}
case $op in
  show)
    for p in "$@"; do
      printf 'Package: %s\n\n' "${p%:native}"
    done ;;
  showmanual)
    grep -vxF -f "$dir/deps" "$dir/pkgs" || test "$?" -eq 1 ;;
  manual|auto|install|remove)
    if [ "$tool" = apt-get ] && [ "$simulate" = 0 ]; then
      test "${DEBIAN_FRONTEND:-}" = noninteractive
    fi
    if [ "$op" = auto ] && [ -n "$marks" ]; then
      for p in "$@"; do echo "${p%:native}"; done > "$marks"
      exit 0
    fi
    if [ "$op" = remove ]; then
      leaving=" "
      for p in "$@"; do leaving="$leaving${p%:native} "; done
      while read -r p d; do
        case $leaving in *" $d "*) ;; *) continue ;; esac
        case $leaving in *" $p "*) continue ;; esac
        if grep -qxF "$p" "$dir/pkgs"; then
          printf 'The following packages have unmet dependencies:\n %s requires %s\n' "$p" "$d"
          exit 100
        fi
      done < "$dir/requires"
      if [ "$yes" = 1 ] && [ -f "$dir/held" ]; then
        for p in "$@"; do
          if grep -qxF "${p%:native}" "$dir/held"; then
            echo 'E: Held packages were changed' >&2
            exit 100
          fi
        done
      fi
    fi
    for p in "$@"; do
      if [ "$simulate" = 1 ]; then
        case $op:$p in
          install:*-) p=${p%-}; printf 'Remv %s [1]\n' "${p%:native}" ;;
          install:*) printf 'Inst %s (1)\n' "${p%:native}" ;;
          remove:*) printf 'Remv %s [1]\n' "${p%:native}" ;;
        esac
        continue
      fi
      p=${p%:native}
      drop "$p" deps
      case $op in
        auto) echo "$p" >> "$dir/deps" ;;
        install) grep -qxF "$p" "$dir/pkgs" || echo "$p" >> "$dir/pkgs" ;;
        remove) drop "$p" pkgs ;;
      esac
    done ;;
  autoremove)
    test "$simulate" = 1
    if [ -n "$marks" ]; then
      awk '
        FILENAME == ARGV[1] { auto[$1] = 1; next }
        FILENAME == ARGV[2] { if (!auto[$1]) keep[$1] = 1; next }
        { from[NR] = $1; to[NR] = $2 }
        END {
          do {
            changed = 0
            for (i in from)
              if (keep[from[i]] && !keep[to[i]]) { keep[to[i]] = 1; changed = 1 }
          } while (changed)
          for (p in auto) if (!keep[p]) print "Remv " p " [1]"
        }
      ' "$marks" "$dir/pkgs" "$dir/requires"
      exit 0
    fi
    required > "$dir/req"
    while read -r p; do
      if ! grep -qxF "$p" "$dir/req"; then printf 'Remv %s [1]\n' "$p"; fi
    done < "$dir/deps" ;;
  *) echo "fake apt: unsupported operation $op" >&2; exit 1 ;;
esac
`
