#!/usr/bin/env bash
# Sourceable Sumo HTTPS transport. The caller supplies request limits, the
# deadline, response state, optional CA path, and the private auth config path.
# Disable tracing before any caller credentials are expanded.
set +o xtrace +o verbose

error() {
  printf 'ERROR fetch-sumo-cli-login-counts.sh: %s\n' "$*" >&2
}

sumo_now_millis() {
  local uptime seconds centiseconds
  # /proc/uptime is monotonic and has centisecond precision.
  read -r uptime _ < /proc/uptime
  seconds=${uptime%%.*}
  centiseconds=${uptime#*.}
  printf '%s' "$((10#$seconds * 1000 + 10#$centiseconds * 10))"
}

sumo_millis_to_seconds() {
  printf '%d.%03d' "$(( $1 / 1000 ))" "$(( $1 % 1000 ))"
}

retry_delay() {
  case "$1" in
    1) printf '1' ;;
    2) printf '2' ;;
    *) printf '4' ;;
  esac
}

sleep_before_retry() {
  local delay_millis=$(( $1 * 1000 )) remaining_millis
  if ((SEARCH_DEADLINE_MS > 0)); then
    remaining_millis=$((SEARCH_DEADLINE_MS - $(sumo_now_millis)))
    ((remaining_millis > 0)) || return 1
    ((delay_millis <= remaining_millis)) || delay_millis="$remaining_millis"
  fi
  sleep "$(sumo_millis_to_seconds "$delay_millis")"
}

response_jq() {
  set +o xtrace +o verbose
  printf '%s' "$RESPONSE_BODY" | jq "$@" 2>/dev/null
}

http_request() {
  set +o xtrace +o verbose
  local method="$1" url="$2" operation="$3" body_file="${4:-}"
  local attempt=1 curl_rc=0 request_timeout request_timeout_millis response retryable delay remaining_millis now_millis
  local -a curl_args

  while ((attempt <= MAX_REQUEST_ATTEMPTS)); do
    RESPONSE_BODY=""
    request_timeout_millis=$((REQUEST_MAX_TIME_SECONDS * 1000))
    if ((SEARCH_DEADLINE_MS > 0)); then
      remaining_millis=$((SEARCH_DEADLINE_MS - $(sumo_now_millis)))
      ((remaining_millis > 0)) || {
        error "$operation exceeded SUMO_SEARCH_TIMEOUT_SECONDS"
        return 1
      }
      ((request_timeout_millis <= remaining_millis)) || request_timeout_millis="$remaining_millis"
    fi
    request_timeout=$(sumo_millis_to_seconds "$request_timeout_millis")

    curl_args=(
      --disable
      --config "$AUTH_CONFIG_FILE"
      --silent --proto '=https'
      --path-as-is
      --connect-timeout "$REQUEST_CONNECT_TIMEOUT_SECONDS"
      --max-time "$request_timeout"
      --write-out $'\n%{http_code}'
      --request "$method"
    )
    if [[ -n "$SUMO_CA_CERT_PATH" ]]; then
      curl_args+=(--cacert "$SUMO_CA_CERT_PATH")
    fi
    if [[ -n "$body_file" ]]; then
      curl_args+=(--header 'Content-Type: application/json' --data-binary "@$body_file")
    fi

    if response=$(curl "${curl_args[@]}" "$url" 2>/dev/null); then
      curl_rc=0
    else
      curl_rc=$?
    fi

    if ((curl_rc != 0)); then
      now_millis=$(sumo_now_millis)
      if ((SEARCH_DEADLINE_MS > 0 && now_millis >= SEARCH_DEADLINE_MS)); then
        error "$operation exceeded SUMO_SEARCH_TIMEOUT_SECONDS"
        return 1
      fi
      # Do not retry POST. Sumo may already have created the search even
      # when this script never saw the response.
      if [[ "$method" != POST ]] && ((attempt < MAX_REQUEST_ATTEMPTS)) && curl_exit_retryable "$curl_rc"; then
        delay=$(retry_delay "$attempt")
        sleep_before_retry "$delay" || {
          error "$operation exceeded SUMO_SEARCH_TIMEOUT_SECONDS"
          return 1
        }
        attempt=$((attempt + 1))
        continue
      fi
      error "$operation request failed after $attempt attempt(s) (curl exit $curl_rc)"
      return 1
    fi

    HTTP_STATUS="${response##*$'\n'}"
    RESPONSE_BODY="${response%$'\n'*}"
    response=""
    # 429 is always retried. Timeouts and 5xx are retried only for GET and DELETE.
    retryable=false
    case "$HTTP_STATUS" in
      429)
        retryable=true
        ;;
      408|425|500|502|503|504)
        [[ "$method" != POST ]] && retryable=true
        ;;
    esac
    if [[ "$retryable" == true && "$attempt" -lt "$MAX_REQUEST_ATTEMPTS" ]]; then
      delay=$(retry_delay "$attempt")
      sleep_before_retry "$delay" || {
        error "$operation exceeded SUMO_SEARCH_TIMEOUT_SECONDS"
        return 1
      }
      attempt=$((attempt + 1))
      continue
    fi
    return 0
  done
  return 1
}

curl_exit_retryable() {
  case "$1" in
    # DNS/connect failures, timeouts, and interrupted transfers can recover.
    # TLS verification, malformed options, and other permanent errors do not.
    5|6|7|18|28|52|55|56) return 0 ;;
    *) return 1 ;;
  esac
}

http_status_ok() {
  local operation="$1" expected="$2"
  if [[ "$HTTP_STATUS" == "$expected" ]]; then
    return 0
  fi
  case "$HTTP_STATUS" in
    401)
      error "$operation failed with HTTP 401 authentication error"
      ;;
    403)
      error "$operation failed with HTTP 403 authorization error"
      ;;
    3[0-9][0-9])
      error "$operation returned HTTP $HTTP_STATUS; redirects are not followed, verify the API endpoint's region"
      ;;
    *)
      error "$operation returned HTTP $HTTP_STATUS after bounded retries"
      ;;
  esac
  return 1
}

# Store credentials in a private curl config, then drop shell copies.
configure_sumo_auth() {
  set +o xtrace +o verbose
  local escaped_access_id="$SUMO_ACCESS_ID" escaped_access_key="$SUMO_ACCESS_KEY"
  local auth_dir auth_owner auth_mode
  auth_dir=${AUTH_CONFIG_FILE%/*}
  [[ "$auth_dir" != "$AUTH_CONFIG_FILE" ]] || auth_dir=.
  if [[ ! -d "$auth_dir" || -L "$auth_dir" ]]; then
    unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
    error "Sumo auth config directory must be a private directory owned by this user"
    return 1
  fi
  auth_owner=$(stat -c '%u' -- "$auth_dir") || {
    unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
    error "could not verify Sumo auth config directory"
    return 1
  }
  auth_mode=$(stat -c '%a' -- "$auth_dir") || {
    unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
    error "could not verify Sumo auth config directory"
    return 1
  }
  if [[ "$auth_owner" != "$EUID" ]] || (( (8#$auth_mode & 077) != 0 )); then
    unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
    error "Sumo auth config directory must be a private directory owned by this user"
    return 1
  fi
  if [[ -e "$AUTH_CONFIG_FILE" || -L "$AUTH_CONFIG_FILE" ]]; then
    unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
    error "Sumo auth config file already exists"
    return 1
  fi

  escaped_access_id=${escaped_access_id//\\/\\\\}
  escaped_access_id=${escaped_access_id//\"/\\\"}
  escaped_access_id=${escaped_access_id//$'\n'/\\n}
  escaped_access_id=${escaped_access_id//$'\r'/\\r}
  escaped_access_id=${escaped_access_id//$'\t'/\\t}
  escaped_access_id=${escaped_access_id//$'\v'/\\v}
  escaped_access_key=${escaped_access_key//\\/\\\\}
  escaped_access_key=${escaped_access_key//\"/\\\"}
  escaped_access_key=${escaped_access_key//$'\n'/\\n}
  escaped_access_key=${escaped_access_key//$'\r'/\\r}
  escaped_access_key=${escaped_access_key//$'\t'/\\t}
  escaped_access_key=${escaped_access_key//$'\v'/\\v}
  if ! (
    umask 077
    set -o noclobber
    printf 'user = "%s:%s"\n' "$escaped_access_id" "$escaped_access_key" > "$AUTH_CONFIG_FILE"
  ); then
    unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
    error "could not securely create Sumo auth config"
    return 1
  fi
  unset SUMO_ACCESS_ID SUMO_ACCESS_KEY
}
