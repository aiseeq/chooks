#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Использование: hook-ms.sh [--q N] [--since ДЛИТ] [--until EPOCH] [--journal ПУТЬ] <подкоманда>" >&2
  exit 2
}

q=95
since=24h
until_epoch=$(date +%s)
journal="${HOME}/.claude/logs/chooks-hooks.tsv"
while (($#)); do
  case "$1" in
    --q|--since|--until|--journal)
      (($# >= 2)) || usage
      key=$1
      value=$2
      shift 2
      case "$key" in
        --q) q=$value ;;
        --since) since=$value ;;
        --until) until_epoch=$value ;;
        --journal) journal=$value ;;
      esac
      ;;
    --) shift; break ;;
    -*) usage ;;
    *) break ;;
  esac
done
[[ $# == 1 ]] || usage
subcommand=$1
[[ $q =~ ^[1-9][0-9]?$|^100$ ]] || usage
[[ $until_epoch =~ ^[0-9]+$ ]] || usage
[[ $since =~ ^[0-9]+(s|m|h|d)$ ]] || usage
[[ -f $journal || -f $journal.1 ]] || { echo "Нет журнала: $journal" >&2; exit 2; }
command -v gawk >/dev/null || { echo "Требуется gawk" >&2; exit 2; }

case ${since: -1} in
  s) factor=1 ;;
  m) factor=60 ;;
  h) factor=3600 ;;
  d) factor=86400 ;;
esac
since_epoch=$((until_epoch - ${since%?} * factor))
threshold=20
((q == 50)) && threshold=3

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
files=()
[[ ! -f $journal.1 ]] || files+=("$journal.1")
[[ ! -f $journal ]] || files+=("$journal")

# Время в поле 1 хранится с часовым поясом; gawk разбирает его без процесса
# date на каждую строку. Пустые необязательные поля TSV не сдвигают колонки.
gawk -F '\t' -v wanted_cmd="$subcommand" -v from="$since_epoch" -v until="$until_epoch" '
  function epoch(ts,    p, year, month, day, hour, minute, second, zone, sign, offset) {
    if (!match(ts, /^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$/, p)) return -1
    year=p[1]; month=p[2]; day=p[3]; hour=p[4]; minute=p[5]; second=p[6]; zone=p[8]
    offset=0
    if (zone != "Z") {
      sign=substr(zone,1,1) == "+" ? 1 : -1
      offset=sign * (substr(zone,2,2)*3600 + substr(zone,5,2)*60)
    }
    return mktime(sprintf("%d %d %d %d %d %d", year, month, day, hour, minute, second), 1) - offset
  }
  $2 == wanted_cmd && $4 ~ /^[0-9]+$/ {
    t=epoch($1)
    if (t > from && t <= until) print $4
  }
' "${files[@]}" >"$tmp/durations" || { echo "Ошибка чтения журнала: $journal" >&2; exit 2; }

count=$(wc -l <"$tmp/durations")
if ((count < threshold)); then
  echo "Мало событий: найдено $count, нужно $threshold" >&2
  exit 3
fi
rank=$(((q * count + 99) / 100))
sort -n "$tmp/durations" | sed -n "${rank}p" | awk '{printf "%d\n", $1}'
