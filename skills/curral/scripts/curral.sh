#!/bin/sh
# Minimal curral client for agents: needs only sh and curl.
#
#   curral.sh status                              (connection check; no secrets shown)
#   curral.sh capabilities                        (who you are to the server, its version, formats)
#   curral.sh login                               (interactive: the user runs it in a terminal)
#   curral.sh schema [database=X] [schema=Y] [table=Z]
#   curral.sh query  [-f json|csv|ndjson|arrow] [-d database] [-o file] [-m max_rows] [-p value]... "SQL"
#   curral.sh dry-run [-d database] [-p value]... "SQL"
#   curral.sh docs [table=X] [schema=Y] [q=TEXT] [fields=header]
#   curral.sh search [table=X] [schema=Y] [limit=N] [fields=header] "QUESTION"
#   curral.sh doc ID
#   curral.sh doc-create FILE|-
#   curral.sh doc-update [-e etag] ID FILE|-     (replaces the content)
#   curral.sh doc-patch  [-e etag] ID FILE|-     (JSON merge patch)
#   curral.sh doc-delete [-e etag] ID
#
# Connection: CURRAL_URL and CURRAL_TOKEN (Bearer) or CURRAL_USER +
# CURRAL_PASSWORD, from the environment or from the file written by login,
# $CURRAL_CONFIG (default ~/.config/curral/credentials, KEY=value lines).
# Credentials in the environment take precedence over the file. CURRAL_CA
# (environment or file) is a PEM file with the CA of a server whose
# certificate the system does not trust. Several servers: one file each,
# chosen with CURRAL_CONFIG=/path/to/file.
# -p: each value becomes $1, $2...; numbers, true, false and null are sent as
#     JSON, anything else as a string (to force a string: -p '"123"').
#
# Output: the response body on stdout (or in -o). Warnings on stderr.
# -m: at most N rows (only lowers the server's limit); the cut is a warning,
#     not an error.
# Exit code: 0 ok; 1 HTTP/network error; 2 usage; 3 result truncated by the
# server's limit (the body is incomplete); 4 error in the middle of the stream;
# 5 no connection configured.
# doc, doc-create, doc-update and doc-patch print the document's ETag on
# stderr; pass it with -e so the write fails (412) if someone changed it since.
set -eu

die() { echo "curral: $*" >&2; exit 2; }
command -v curl >/dev/null || die "curl not found"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
umask 077

cmd=${1:-}
[ $# -gt 0 ] && shift
case $cmd in
login | status | capabilities | schema | query | dry-run | docs | search | doc | doc-create | doc-update | doc-patch | doc-delete) ;;
*)
	sed -n '2,35p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
	;;
esac
self=$(cd "$(dirname "$0")" && pwd)/$(basename "$0")
config=${CURRAL_CONFIG:-${XDG_CONFIG_HOME:-${HOME:-}/.config}/curral/credentials}
nl='
'

check_url() {
	case $1 in
	[Hh][Tt][Tt][Pp][Ss]://*) ;;
	[Hh][Tt][Tt][Pp]://*)
		authority=${1#*://}
		authority=${authority%%[/?#]*}
		host_and_port=${authority##*@}
		octet='(0|[1-9][0-9]?|1[0-9]{2}|2[0-4][0-9]|25[0-5])'
		ipv6_loopback='((0{1,4}:){7}|((0{1,4}:)*0{1,4})?::(0{1,4}:)*)0{0,3}1'
		case $host_and_port in
		*"$nl"*) ;;
		*)
			if printf '%s\n' "$host_and_port" | LC_ALL=C grep -Eixq "(localhost\.?|\[$ipv6_loopback\]|127(\.$octet){3})(:[0-9]+)?"; then
				return
			fi
			;;
		esac
		[ "$2" = 1 ] || die 'remote HTTP is disabled. Use HTTPS or set CURRAL_ALLOW_HTTP=1.'
		echo 'curral: warning: remote HTTP sends credentials in cleartext. Use HTTPS.' >&2
		;;
	*) die 'CURRAL_URL must start with https:// or http://' ;;
	esac
}

# login: asks for the connection in the user's terminal (the password is not
# echoed) and writes it to $config, so it never passes through an agent's
# command line or conversation.
if [ "$cmd" = login ]; then
	[ -t 0 ] || die "login is interactive: the user must run it in their own terminal: $self login"
	trap 'stty echo 2>/dev/null; rm -rf "$tmp"' EXIT
	trap 'exit 130' INT TERM
	printf 'curral URL%s: ' "${CURRAL_URL:+ [$CURRAL_URL]}" >&2
	read -r new_url
	new_url=${new_url:-${CURRAL_URL:-}}
	[ -n "$new_url" ] || die "a URL is required"
	f_allow_http=''
	if [ -f "$config" ]; then
		f_allow_http=$(sed -n 's/^CURRAL_ALLOW_HTTP=//p' "$config" | tail -n 1)
	fi
	check_url "$new_url" "${CURRAL_ALLOW_HTTP-$f_allow_http}"
	printf 'User (empty to use an API key or token): ' >&2
	read -r new_user
	stty -echo
	if [ -n "$new_user" ]; then printf 'Password for %s: ' "$new_user" >&2; else printf 'API key or token: ' >&2; fi
	read -r secret
	stty echo
	echo >&2
	[ -n "$secret" ] || die "nothing typed; the file was not changed"
	mkdir -p "$(dirname "$config")"
	{
		printf 'CURRAL_URL=%s\n' "$new_url"
		[ "$f_allow_http" != 1 ] || printf 'CURRAL_ALLOW_HTTP=1\n'
		if [ -n "$new_user" ]; then
			printf 'CURRAL_USER=%s\nCURRAL_PASSWORD=%s\n' "$new_user" "$secret"
		else
			printf 'CURRAL_TOKEN=%s\n' "$secret"
		fi
	} >"$config.tmp"
	chmod 600 "$config.tmp"
	mv "$config.tmp" "$config"
	echo "curral: saved to $config" >&2
	[ -z "${CURRAL_TOKEN:-}${CURRAL_USER:-}" ] ||
		echo "curral: warning: CURRAL_TOKEN/CURRAL_USER in this environment take precedence over the file" >&2
	CURRAL_URL='' CURRAL_TOKEN='' CURRAL_USER='' CURRAL_PASSWORD='' CURRAL_CONFIG=$config sh "$self" capabilities >/dev/null
	exit
fi

# Fill what the environment does not set from $config. Parsed, not sourced:
# values are literal, without quotes.
from=environment
f_allow_http=''
if [ -f "$config" ]; then
	case $(ls -lLd -- "$config") in
	-???------*) ;;
	*) echo "curral: warning: $config is readable by other users; run: chmod 600 $config" >&2 ;;
	esac
	f_url='' f_token='' f_user='' f_password='' f_ca=''
	while IFS= read -r line || [ -n "$line" ]; do
		case $line in
		CURRAL_URL=*) f_url=${line#*=} ;;
		CURRAL_TOKEN=*) f_token=${line#*=} ;;
		CURRAL_USER=*) f_user=${line#*=} ;;
		CURRAL_PASSWORD=*) f_password=${line#*=} ;;
		CURRAL_CA=*) f_ca=${line#*=} ;;
		CURRAL_ALLOW_HTTP=*) f_allow_http=${line#*=} ;;
		esac
	done <"$config"
	CURRAL_URL=${CURRAL_URL:-$f_url}
	CURRAL_CA=${CURRAL_CA:-$f_ca}
	if [ -z "${CURRAL_TOKEN:-}${CURRAL_USER:-}" ]; then
		CURRAL_TOKEN=$f_token CURRAL_USER=$f_user CURRAL_PASSWORD=$f_password
		from=$config
	fi
fi

unconfigured() {
	echo "curral: no connection configured ($1)." >&2
	echo "curral: the user must run, in their own terminal: $self login" >&2
	exit 5
}
[ -n "${CURRAL_URL:-}" ] || unconfigured "no CURRAL_URL"
check_url "$CURRAL_URL" "${CURRAL_ALLOW_HTTP-$f_allow_http}"

# Credentials go in a curl config file, not on the command line (ps).
cfg_quote() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
if [ -n "${CURRAL_TOKEN:-}" ]; then
	printf 'header = "Authorization: Bearer %s"\n' "$(cfg_quote "$CURRAL_TOKEN")" >"$tmp/auth"
	auth="API key/token"
elif [ -n "${CURRAL_USER:-}" ]; then
	printf 'user = "%s:%s"\n' "$(cfg_quote "$CURRAL_USER")" "$(cfg_quote "${CURRAL_PASSWORD:-}")" >"$tmp/auth"
	auth="user $CURRAL_USER"
else
	unconfigured "no CURRAL_TOKEN or CURRAL_USER"
fi
if [ -n "${CURRAL_CA:-}" ]; then
	[ -r "$CURRAL_CA" ] || die "CURRAL_CA: cannot read $CURRAL_CA"
	printf 'cacert = "%s"\n' "$(cfg_quote "$CURRAL_CA")" >>"$tmp/auth"
fi

# json_string: one argument -> escaped JSON string.
json_string() {
	printf '%s\n' "$1" | LC_ALL=C awk 'BEGIN {
		for (i = 1; i < 32; i++) escapes[sprintf("%c", i)] = sprintf("\\u%04x", i)
		escapes["\t"] = "\\t"; escapes["\r"] = "\\r"
		escapes["\\"] = "\\\\"; escapes["\""] = "\\\""
		printf "\""
	}
	{
		if (NR > 1) printf "\\n"
		for (i = 1; i <= length($0); i++) {
			c = substr($0, i, 1)
			printf "%s", (c in escapes ? escapes[c] : c)
		}
	}
	END { printf "\"" }'
}

json_param() {
	case $1 in
	true | false | null) printf '%s' "$1"; return ;;
	*"$nl"*) json_string "$1"; return ;;
	esac
	# grep sees a single line here. A JSON string may contain only valid
	# escapes and bytes outside the ASCII control range.
	controls=$(printf '\001-\037')
	if printf '%s\n' "$1" | LC_ALL=C grep -Exq '(-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?|"([^"\\'"$controls"']|\\(["\\/bfnrt]|u[0-9a-fA-F]{4}))*")'; then
		printf '%s' "$1"
	else
		json_string "$1"
	fi
}

cr=$(printf '\r')

check_id() {
	case $1 in
	"" | *[!a-z0-9]*) die "invalid document id: $1" ;;
	esac
}

# request: runs curl and handles status, headers and trailers.
request() {
	out=${OUT:--}
	set +e
	status=$(curl -q --proto '=http,https' --globoff -sS -K "$tmp/auth" -D "$tmp/headers" -o "$tmp/body" -w '%{http_code}' "$@")
	rc=$?
	set -e
	if [ "$rc" -ne 0 ]; then
		# A partial body from a dropped connection is not a valid result.
		echo "curral: network/connection failure (curl $rc); incomplete result, discard it" >&2
		[ -s "$tmp/body" ] && cat "$tmp/body" >&2
		exit 1
	fi
	hdr() { tr -d '\r' <"$tmp/headers" | awk -v k="$1" 'BEGIN{IGNORECASE=1} tolower($0) ~ "^" tolower(k) ":" {sub(/^[^:]*: */, ""); v=$0} END{print v}'; }
	reqid=$(hdr X-Request-Id)
	if [ "$status" -ge 300 ] && [ "$status" -lt 400 ]; then
		echo "curral: HTTP $status: server URL redirects (request $reqid). Set CURRAL_URL to the final server URL." >&2
		exit 1
	fi
	if [ "$status" -ge 400 ]; then
		echo "curral: HTTP $status (request $reqid)" >&2
		retry=$(hdr Retry-After)
		[ -n "$retry" ] && echo "curral: Retry-After: ${retry}s" >&2
		case $cmd in
		docs | search | doc*)
			# The docs routes do not exist on a server started without
			# --docs-dir: plain-text 404 from the router, not a JSON error.
			if [ "$status" = 404 ] && ! grep -q '^{' "$tmp/body"; then
				echo "curral: semantic documents are not enabled on this server (no --docs-dir); go on with /v1/schema alone" >&2
				exit 1
			fi
			;;
		esac
		cat "$tmp/body" >&2
		echo >&2
		exit 1
	fi
	if [ "$out" = - ]; then cat "$tmp/body"; else cp "$tmp/body" "$out"; fi
	err=$(hdr X-Curral-Error)
	rows=$(hdr X-Curral-Row-Count)
	max=$(hdr X-Curral-Max-Rows)
	if [ "$err" = "row limit reached" ] && [ -n "${maxrows:-}" ] && [ "$max" = "$maxrows" ]; then
		# A cut requested with -m: a sample, not a failure.
		echo "curral: sample of $rows rows (limit requested with -m); the query has more rows" >&2
	elif [ "$err" = "row limit reached" ]; then
		echo "curral: WARNING result TRUNCATED at $rows rows (limit $max); rows are missing: aggregate in SQL or split the query" >&2
		exit 3
	elif [ -n "$err" ]; then
		echo "curral: ERROR in the middle of the result ($rows rows sent, request $reqid): $err" >&2
		exit 4
	fi
	[ -n "$rows" ] && [ "$out" != - ] && echo "curral: $rows rows in $out" >&2
	tag=$(hdr ETag)
	[ -n "$tag" ] && echo "curral: ETag: $tag" >&2
	return 0
}

url=${CURRAL_URL%/}

case $cmd in
status)
	[ $# -eq 0 ] || die "usage: status"
	echo "curral: $url, $auth (from $from)" >&2
	OUT=- request "$url/v1/databases"
	;;
capabilities)
	[ $# -eq 0 ] || die "usage: capabilities"
	OUT=- request "$url/v1/capabilities"
	;;
schema)
	for kv in "$@"; do
		case $kv in
		database=* | schema=* | table=*) ;;
		*) die "invalid filter: $kv (use database=, schema=, table=)" ;;
		esac
	done
	# Each filter becomes "--data-urlencode k=v" as separate quoted words: a
	# value with spaces must never turn into curl options (-x would leak the
	# credentials to a proxy).
	for kv in "$@"; do
		set -- "$@" --data-urlencode "$kv"
		shift
	done
	OUT=- request -G "$@" "$url/v1/schema"
	;;
query | dry-run)
	format=json database="" OUT=- params="" maxrows=""
	while getopts f:d:o:m:p: opt; do
		case $opt in
		f) format=$OPTARG ;;
		d) database=$OPTARG ;;
		o) OUT=$OPTARG ;;
		m) case $OPTARG in *[!0-9]* | "") die "-m needs an integer" ;; esac; maxrows=$OPTARG ;;
		p) params="${params:+$params,}$(json_param "$OPTARG")" ;;
		*) die "invalid option" ;;
		esac
	done
	shift $((OPTIND - 1))
	[ $# -eq 1 ] || die "pass the SQL as a single argument, after the options"
	sql=$(json_string "$1")
	{
		printf '{"sql":%s,"format":%s' "$sql" "$(json_string "$format")"
		[ -n "$params" ] && printf ',"params":[%s]' "$params"
		[ -n "$database" ] && printf ',"database":%s' "$(json_string "$database")"
		[ -n "$maxrows" ] && printf ',"max_rows":%s' "$maxrows"
		[ "$cmd" = dry-run ] && printf ',"dry_run":true'
		printf '}'
	} >"$tmp/req"
	OUT=$OUT request -H 'Content-Type: application/json' --data-binary "@$tmp/req" "$url/v1/query"
	;;
docs)
	for kv in "$@"; do
		case $kv in
		table=* | tables=* | schema=* | schemas=* | q=* | fields=* | access=*) ;;
		*) die "invalid filter: $kv (use table=, tables=, schema=, schemas=, q=, fields=header, access=true)" ;;
		esac
	done
	# Each filter becomes "--data-urlencode k=v" as separate quoted words: a
	# value with spaces must never turn into curl options (-x would leak the
	# credentials to a proxy).
	for kv in "$@"; do
		set -- "$@" --data-urlencode "$kv"
		shift
	done
	OUT=- request -G "$@" "$url/v1/docs"
	;;
search)
	[ $# -ge 1 ] || die "usage: search [table=X|tables=A,B] [schema=Y|schemas=A,B] [limit=N] [fields=header] [access=true] \"QUESTION\""
	body=""
	while [ $# -gt 1 ]; do
		case $1 in
		table=* | schema=* | fields=*)
			body="$body,\"${1%%=*}\":$(json_string "${1#*=}")" ;;
		tables=* | schemas=*)
			key=${1%%=*}
			arr=""
			oldifs=$IFS
			IFS=,
			for item in ${1#*=}; do
				[ -n "$item" ] && arr="${arr:+$arr,}$(json_string "$item")"
			done
			IFS=$oldifs
			body="$body,\"$key\":[$arr]" ;;
		access=true | access=false)
			body="$body,\"access\":${1#access=}" ;;
		limit=*)
			case ${1#limit=} in *[!0-9]* | "") die "limit= needs an integer" ;; esac
			body="$body,\"limit\":${1#limit=}" ;;
		*) die "invalid option: $1 (use table=, tables=, schema=, schemas=, limit=, fields=header, access=true; the question goes last)" ;;
		esac
		shift
	done
	printf '{"q":%s%s}' "$(json_string "$1")" "$body" >"$tmp/req"
	OUT=- request -H 'Content-Type: application/json' --data-binary "@$tmp/req" "$url/v1/docs/search"
	;;
doc)
	[ $# -eq 1 ] || die "usage: doc ID"
	check_id "$1"
	OUT=- request "$url/v1/docs/$1"
	;;
doc-create)
	[ $# -eq 1 ] || die "usage: doc-create FILE|-"
	OUT=- request -H 'Content-Type: application/json' --data-binary "@$1" "$url/v1/docs"
	;;
doc-update | doc-patch | doc-delete)
	etag=""
	while getopts e: opt; do
		case $opt in
		e) case $OPTARG in *"$nl"* | *"$cr"*) die "-e: invalid ETag" ;; esac; etag=$OPTARG ;;
		*) die "invalid option" ;;
		esac
	done
	shift $((OPTIND - 1))
	check_id "${1:-}"
	if [ "$cmd" = doc-delete ]; then
		[ $# -eq 1 ] || die "usage: doc-delete [-e etag] ID"
		set -- -X DELETE "$url/v1/docs/$1"
	else
		[ $# -eq 2 ] || die "usage: $cmd [-e etag] ID FILE|-"
		method=PUT ctype=application/json
		[ "$cmd" = doc-patch ] && method=PATCH ctype=application/merge-patch+json
		set -- -X "$method" -H "Content-Type: $ctype" --data-binary "@$2" "$url/v1/docs/$1"
	fi
	[ -n "$etag" ] && set -- -H "If-Match: $etag" "$@"
	OUT=- request "$@"
	;;
esac
