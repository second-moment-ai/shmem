#!/usr/bin/env bash
#
# Turn a release's written notes into the Discord message that announces it.
#
# Usage: release-announcement.sh <tag> <release-url> <notes-file> [note-file]
#
# Prints the webhook payload (JSON) on stdout. The message is the version,
# the notes' opening summary, the bold lead of each bullet under its section
# heading, a link to the full notes and the upgrade command. The optional
# note file holds a few words from the maintainer, added at the end.
#
# Discord refuses a message over 2000 characters, so bullets are dropped from
# the end until it fits, with a count of how many were left for the full
# notes.
#
# Fails when the notes have no summary or no bullets: a release whose body is
# still the install pointer that release.yml publishes has nothing to
# announce yet.
#
# Run it on any notes file to see what would be posted:
#   gh release view v1.2.3 --json body --jq .body > notes.md
#   .github/scripts/release-announcement.sh v1.2.3 https://example.com notes.md | jq -r .content

set -euo pipefail

if [ $# -lt 3 ] || [ $# -gt 4 ]; then
  echo "usage: $0 <tag> <release-url> <notes-file> [note-file]" >&2
  exit 2
fi
TAG=$1 URL=$2 NOTES=$3 NOTE_FILE=${4:-/dev/null}

jq -n --arg tag "$TAG" --arg url "$URL" \
  --rawfile notes "$NOTES" --rawfile note "$NOTE_FILE" '
  # Leave room under the 2000-character limit: Discord may count a
  # character outside the Basic Multilingual Plane as two.
  1900 as $limit

  | ($notes | gsub("\r"; "") | split("\n")) as $lines

  # The notes proper end at the first horizontal rule; the install pointer
  # follows it.
  | ($lines | index("---") // length) as $end
  | $lines[:$end] as $body

  # Summary: everything before the first heading or bullet, as one line.
  | ([$body | limit(1; to_entries[] | select(.value | test("^(#|[-*] )"))) | .key][0] // ($body | length)) as $first
  | ($body[:$first] | map(select(test("\\S"))) | join(" ")) as $summary

  # Bullets, each under the heading it follows. A bullet is shown as its
  # bold lead, or its first 120 characters when it has none.
  | (reduce $body[$first:][] as $l ({section: "", items: []};
      if ($l | test("^#+ ")) then .section = ($l | sub("^#+ +"; "") | sub(" +$"; ""))
      elif ($l | test("^[-*] ")) then
        ($l | sub("^[-*] +"; "")) as $text
        | (($text | capture("^\\*\\*(?<lead>.+?)\\*\\*").lead | sub("[,:]$"; ""))
           // (if ($text | length) > 120 then $text[:119] + "…" else $text end)) as $lead
        | .items += [{section, $lead}]
      else . end) | .items) as $items

  | if $summary == "" or ($items | length) == 0 then
      error("the notes for \($tag) have no summary or no bullets; write the release notes before announcing it")
    else . end

  | def render($n):
      ($items[:$n]) as $shown
      | (($items | length) - $n) as $rest
      | ([$shown[].section] | unique_by(. as $s | $shown | map(.section) | index($s))) as $sections
      | (["## shmem \($tag) is out", $summary, ""]
         + [$sections[] as $s
            | (if $s != "" then ["**\($s)**"] else [] end)
              + [$shown[] | select(.section == $s) | "> - \(.lead)"]
            | .[]]
         + (if $rest > 0 then ["> …and \($rest) more in the full notes"] else [] end)
         # The angle brackets keep Discord from adding a link preview.
         + ["", "**[Read the full release notes →](<\($url)>)**",
            "", "Upgrade with `shmem upgrade`."]
         + (($note | sub("^\\s+"; "") | sub("\\s+$"; "")) as $n
            | if $n != "" then ["", $n] else [] end))
      | join("\n");

  ([range(($items | length); 0; -1) | render(.) | select(length <= $limit)][0]
   // error("the announcement for \($tag) is over \($limit) characters even with one bullet; shorten the summary or the note")) as $content

  # allowed_mentions: nothing in the notes can ping a role or @everyone.
  | {content: $content, allowed_mentions: {parse: []}}'
