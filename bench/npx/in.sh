#!/bin/bash
# Runs inside the measured container, as root.
case "$1" in
rx)   awk '/eth0:/{sub(/.*eth0:/,""); print $1}' /proc/net/dev ;;
du)   # du <path>: disk KiB, apparent bytes, files
      [ -e "$2" ] || { echo "0 0 0"; exit; }
      echo "$(du -sk "$2" | cut -f1) $(du -sb "$2" | cut -f1) $(find "$2" -type f | wc -l)" ;;
wait) # wait <url> <start ns>: seconds until the URL answers 200 with a page
      for i in $(seq 1 1200); do
        if curl -fsS -m 2 "$2" 2>/dev/null | grep -qi '<html'; then
          awk -v a="$3" -v b="$(date +%s%N)" 'BEGIN{printf "%.2f\n",(b-a)/1e9}'; exit; fi
        sleep 0.05
      done; echo timeout; exit 1 ;;
mem)  # every process except PID 1 (sleep) and this script's own: count, PSS, RSS, names; then cgroup anon
      n=0; pss=0; rss=0; names=""
      for d in /proc/[0-9]*; do
        p=${d#/proc/}; [ "$p" = 1 ] || [ "$p" = $$ ] && continue
        [ -r "$d/smaps_rollup" ] || continue
        pp=$(awk '/^PPid/{print $2}' "$d/status" 2>/dev/null); [ "$pp" = $$ ] && continue
        r=$(awk '/^Pss:/{p=$2}/^Rss:/{r=$2}END{print p+0,r+0}' "$d/smaps_rollup" 2>/dev/null) || continue
        [ "${r#* }" = 0 ] && continue
        n=$((n+1)); pss=$((pss+${r% *})); rss=$((rss+${r#* }))
        names="$names$(tr '\0' ' ' < "$d/cmdline" | cut -c1-90)=${r% *}KB; "
      done
      echo "$n|$pss|$rss|$(awk '/^anon /{print $2}' /sys/fs/cgroup/memory.stat)|$names" ;;
esac
