#!/usr/bin/awk -f
# Tidies `cog changelog --at <tag> -t full_hash` for a GitHub release: one list per section, in the
# order the sections first appear, with no blank lines inside a list and one between sections. A
# release after release candidates gets their changes too, under the same headings rather than as
# separate blocks. Drops the version headings, the "- - -" separators and the version bump commits.
/^#### / {
  section = $0
  if (!(section in items)) {
    order[++sections] = section
    items[section] = ""
  }
  next
}
$0 == "- - -" { next }
/^- / {
  if ($0 ~ /\(\*\*version\*\*\) v[0-9]/) next
  items[section] = items[section] $0 "\n"
}
END {
  for (i = 1; i <= sections; i++) {
    if (items[order[i]] == "") continue
    if (printed) printf "\n"
    printf "%s\n%s", order[i], items[order[i]]
    printed = 1
  }
}
