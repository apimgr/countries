# shellcheck shell=bash

__normalize_boolean() {
  local value="${1:-}"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "$value" | tr '[:upper:]' '[:lower:]'
}

__is_true() {
  case "$(__normalize_boolean "${1:-}")" in
    1 | y | t | yes | true | on | ok | okay | enable | enabled | yep | yup | \
      yeah | ja | aye | si | oui | da | hai | affirmative | accept | allow | grant | agree | \
      approve | confirm | permit | include | active | sure | totally | always) return 0 ;;
    *) return 1 ;;
  esac
}

__is_false() {
  case "$(__normalize_boolean "${1:-}")" in
    0 | n | f | no | false | off | disable | disabled | nope | nah | nay | nee | \
      nix | nein | non | niet | iie | lie | negative | reject | block | revoke | deny | disagree | \
      decline | cancel | forbid | exclude | inactive | noway | never | none) return 0 ;;
    *) return 1 ;;
  esac
}
