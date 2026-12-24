#!/bin/sh
# Sends each published file to VirusTotal (about 70 antivirus engines) and
# writes the result to the run summary. Report only: it never fails a
# release, but anything flagged shows as a warning.
# Usage: VT_API_KEY=... virustotal.sh FILE...
set -eu
api=https://www.virustotal.com/api/v3
summary=${GITHUB_STEP_SUMMARY:-/dev/stdout}
if [ -z "${VT_API_KEY:-}" ]; then
  echo "::notice::No VT_API_KEY secret, so nothing was sent to VirusTotal."
  exit 0
fi
# The key goes to curl in a private file, never on its command line, so it
# can't show up in the process list. curl ignores any curl config file (-q),
# only talks HTTPS, never follows redirects and reads URLs literally.
umask 077
header=$(mktemp)
trap 'rm -f "$header"' EXIT
printf 'x-apikey: %s\n' "$VT_API_KEY" > "$header"
unset VT_API_KEY
vt() { curl -q -sS --globoff --proto =https --retry 3 --max-time 300 -H "@$header" "$@"; }
# With VT_RESULT_DIR set, each finished result is also saved there as
# NAME.virustotal.json (file name, sha256, counts and date only), for the
# release and the website's VirusTotal badge.
result_file() { # $1 = the stats JSON object
  [ -n "${VT_RESULT_DIR:-}" ] || return 0
  printf '%s' "$1" | jq -c --arg file "$name" --arg sha256 "$sha" --arg checked "$(date -u +%Y-%m-%d)" \
    '{file: $file, sha256: $sha256, malicious: (.malicious // 0), suspicious: (.suspicious // 0),
      total: ((.malicious // 0) + (.suspicious // 0) + (.undetected // 0) + (.harmless // 0)), checked: $checked}' \
    > "$VT_RESULT_DIR/$name.virustotal.json" || rm -f "$VT_RESULT_DIR/$name.virustotal.json"
}
report_line() {
  if [ "$flagged" -gt 0 ]; then
    echo "::warning::VirusTotal: $name: $stats. Check for a false alarm: $report"
  fi
  printf '| %s | %s | [report](%s) |\n' "$name" "$stats" "$report" >> "$summary"
}
printf '### VirusTotal\n\n| File | Flagged | Report |\n|---|---|---|\n' >> "$summary"
for file in "$@"; do
  name=$(basename "$file")
  sha=$(sha256sum "$file" | cut -d ' ' -f1)
  report="https://www.virustotal.com/gui/file/$sha"
  size=$(wc -c < "$file")
  # A file VirusTotal already knows (say, on a re-run) isn't sent again.
  known=$(vt "$api/files/$sha" | jq -c '.data.attributes.last_analysis_stats // empty' 2>/dev/null || :)
  if [ -n "$known" ]; then
    stats=$(printf '%s' "$known" | jq -r '"\(.malicious) malicious, \(.suspicious) suspicious, out of \(.malicious + .suspicious + .undetected + .harmless)"')
    flagged=$(printf '%s' "$known" | jq -r '.malicious + .suspicious')
    result_file "$known"
    report_line
    continue
  fi
  url="$api/files"
  if [ "$size" -gt 33554432 ]; then
    given=$(vt "$api/files/upload_url" | jq -r '.data // empty' 2>/dev/null || :)
    # Large files go to an upload address VirusTotal hands out. The key and
    # the file are only sent there if it is on www.virustotal.com or
    # VirusTotal's large-file host bigfiles.virustotal.com, and only over
    # HTTPS (VirusTotal's addresses may start with http://).
    case "$given" in
      https://www.virustotal.com/*|https://bigfiles.virustotal.com/*) url=$given ;;
      http://www.virustotal.com/*|http://bigfiles.virustotal.com/*) url="https://${given#http://}" ;;
      '') url=
        echo "::warning::VirusTotal did not give an upload address for $name." ;;
      *) url=
        # Only a plain scheme and host name are shown, never the rest of the
        # address; anything unusual is not echoed at all.
        host=$(printf '%s\n' "$given" | head -n 1 | cut -c1-200 |
          sed -nE 's#^(https?://[A-Za-z0-9.-]{1,100}(:[0-9]{1,5})?)([/?\#].*)?$#\1#p')
        echo "::warning::VirusTotal gave an upload address ${host:+on $host }that is not on VirusTotal's own hosts, so $name was not sent." ;;
    esac
  fi
  id=
  if [ -n "$url" ]; then
    # curl's own errors could include the upload address, so they are not shown.
    id=$(vt -F "file=@$file" "$url" 2>/dev/null | jq -r '.data.id // empty' 2>/dev/null || :)
  fi
  if [ -z "$id" ]; then
    echo "::warning::$name could not be sent to VirusTotal."
    printf '| %s | not sent | |\n' "$name" >> "$summary"
    continue
  fi
  # The free API allows 4 requests a minute: check every 20 seconds, for up
  # to 20 minutes.
  stats=
  for _ in $(seq 1 60); do
    sleep 20
    result=$(vt "$api/analyses/$id" 2>/dev/null || :)
    if [ "$(printf '%s' "$result" | jq -r '.data.attributes.status // empty')" = completed ]; then
      stats=$(printf '%s' "$result" | jq -r '.data.attributes.stats | "\(.malicious) malicious, \(.suspicious) suspicious, out of \(.malicious + .suspicious + .undetected + .harmless)"')
      flagged=$(printf '%s' "$result" | jq -r '.data.attributes.stats | .malicious + .suspicious')
      result_file "$(printf '%s' "$result" | jq -c '.data.attributes.stats')"
      break
    fi
  done
  if [ -z "$stats" ]; then
    echo "::warning::VirusTotal had not finished with $name after 20 minutes: $report"
    printf '| %s | still scanning | [report](%s) |\n' "$name" "$report" >> "$summary"
    continue
  fi
  report_line
done
