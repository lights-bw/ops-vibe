#!/usr/bin/env bash
set -euo pipefail

log="${1:-}"
if [[ -z "$log" ]]; then
  echo "usage: $0 <access.log>" >&2
  exit 4
fi
if [[ ! -f "$log" ]]; then
  echo "top.sh: $log: no such file" >&2
  exit 4
fi
if [[ ! -r "$log" ]]; then
  echo "top.sh: $log: permission denied" >&2
  exit 4
fi

awk '
NF >= 9 {
    cnt[$1]++
    valid++
    if ($9 ~ /^5[0-9][0-9]$/) fives++
    next
}
{ printf "skip:malformed line %d\n", NR > "/dev/stderr" }
END {
    if (valid == 0) { print "no data"; exit 0 }
    n = 0
    for (ip in cnt) ips[n++] = ip
    limit = 3
    if (n < limit) limit = n
    for (i = 0; i < limit; i++) {
        best = i
        for (j = i + 1; j < n; j++)
            if (cnt[ips[j]] > cnt[ips[best]] ||
                (cnt[ips[j]] == cnt[ips[best]] && ips[j] < ips[best])) best = j
        t = ips[i]; ips[i] = ips[best]; ips[best] = t
        print ips[i], cnt[ips[i]]
    }
    printf "5xx_ratio=%.2f%%\n", fives * 100 / valid
}
' "$log"
