#!/bin/zsh
#
# run-with-env.zsh — launcher: load the operator's credentials from ~/.zshrc, then start the scraper.
#
# READ THIS BEFORE USING IT
#
#   ~/.zshrc is a program, not a data file: it can contain arbitrary commands. This launcher therefore
#   does not parse it. It SOURCES it, which runs every command in it, exactly as opening a terminal does.
#   Use the launcher only on your own account and knowing what your ~/.zshrc does. Nothing in this
#   project calls it automatically; running it is your explicit decision.
#
#   Preferred instead: start the scraper from a terminal whose shell has already loaded the variables
#   (`./bin/scraper doctor`). For unattended runs inject the variables from the approved secret store
#   or vault; do not rely on an interactive shell profile (see README and docs/security.md).
#
# What it does, in this order
#
#   1. resolves the scraper binary and the configuration file (same rule as the scraper:
#      --config FILE, else $EE_CONFIG, else ./config.yaml);
#   2. reads the NAMES of the two credential variables from the configuration (ado.token_env and
#      jira.token_env; defaults ADO_PAT and JIRA_API_TOKEN);
#   3. switches command tracing off and sources ${ZDOTDIR:-$HOME}/.zshrc with all output discarded;
#   4. checks, by name, that both variables are non-empty and marks them exported for the scraper
#      process — the values are never printed, logged, copied, written to a file or passed as arguments;
#   5. replaces itself with the scraper and the arguments you gave (exec).
#
#   It never dumps the environment and never edits or copies ~/.zshrc.
#
# Usage
#   scripts/run-with-env.zsh [global flags] <command> [flags]
#   scripts/run-with-env.zsh doctor
#   scripts/run-with-env.zsh --config /path/to/config.yaml sync
#
# Exit status: the scraper's own (0 success, 1 error, 2 partial, 3 interrupted), or
#   78 when the launcher could not prepare the environment, 127 when bin/scraper is missing.

emulate -R zsh
unsetopt xtrace verbose

_ee_fail() {
  builtin print -u2 -r -- "run-with-env: $1"
  builtin exit ${2:-78}
}

# ---- 1. binary and configuration file (nothing is sourced yet)

_ee_root=${0:A:h:h}
_ee_bin=$_ee_root/bin/scraper
[[ -x $_ee_bin ]] || _ee_fail "scraper binary not found at $_ee_bin (run: make build)" 127

_ee_config=""
_ee_args=("$@")
integer _ee_i=1
while (( _ee_i <= ${#_ee_args} )); do
  case ${_ee_args[_ee_i]} in
    --config|-config)         _ee_config=${_ee_args[_ee_i+1]:-}; (( _ee_i += 2 )) ;;
    --config=*|-config=*)     _ee_config=${_ee_args[_ee_i]#*=};  (( _ee_i += 1 )) ;;
    --log-format|-log-format) (( _ee_i += 2 )) ;;
    --log-format=*|-log-format=*|--verbose|-verbose|--verbose=*|-verbose=*) (( _ee_i += 1 )) ;;
    *) break ;;
  esac
done
[[ -n $_ee_config ]] || _ee_config=${EE_CONFIG:-config.yaml}

# ---- 2. names of the credential variables (names only; the configuration holds no values)

# Prints the value of "token_env" inside one top-level section of the YAML file, without quotes or comment.
_ee_token_env_of() {
  local section=$1 file=$2 line current="" value
  [[ -r $file ]] || return 0
  while IFS= read -r line; do
    if [[ $line =~ '^([A-Za-z_][A-Za-z0-9_]*):' ]]; then
      current=${match[1]}
      continue
    fi
    if [[ $current == $section && $line =~ '^[[:space:]]+token_env:[[:space:]]*(.*)$' ]]; then
      value=${match[1]}
      value=${value%%\#*}
      value=${value//[[:space:]\"\']/}
      builtin print -r -- $value
      return 0
    fi
  done < $file
}

_ee_ado_name=$(_ee_token_env_of ado $_ee_config)
_ee_jira_name=$(_ee_token_env_of jira $_ee_config)
[[ -n $_ee_ado_name ]] || _ee_ado_name=ADO_PAT
[[ -n $_ee_jira_name ]] || _ee_jira_name=JIRA_API_TOKEN
for _ee_name in $_ee_ado_name $_ee_jira_name; do
  # The offending text is deliberately not echoed: a value pasted where a name belongs must not reach a terminal or log.
  [[ $_ee_name =~ '^[A-Za-z_][A-Za-z0-9_]*$' ]] ||
    _ee_fail "ado.token_env / jira.token_env in $_ee_config must each be the NAME of an environment variable"
done

# ---- 3. source ~/.zshrc: tracing off, no output, no terminal input

_ee_rc=${ZDOTDIR:-$HOME}/.zshrc
[[ -r $_ee_rc ]] ||
  _ee_fail "$_ee_rc is not readable; start the scraper from a shell that already has $_ee_ado_name and $_ee_jira_name"
_ee_start=$PWD

{
  source $_ee_rc
  # Whatever the profile changed (tracing, aliases, other options) is reset before any output is possible again.
  emulate -R zsh
  unsetopt xtrace verbose aliases
} >/dev/null 2>&1 </dev/null

builtin cd -q -- $_ee_start 2>/dev/null || _ee_fail "cannot return to the starting directory $_ee_start"

# ---- 4. presence check by name; values are never expanded into output

for _ee_name in $_ee_ado_name $_ee_jira_name; do
  if [[ -z ${${(P)_ee_name}//[[:space:]]/} ]]; then
    _ee_fail "environment variable $_ee_name is not set after loading $_ee_rc (a profile that returns early for non-interactive shells never reaches its exports)"
  fi
  builtin export -- $_ee_name
done

# ---- 5. hand over to the scraper

exec $_ee_bin "$@"
