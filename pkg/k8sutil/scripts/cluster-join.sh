#!/bin/bash
# Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

# Return ordinary shell success/failure, never an HTTP status modulo 256.
# Response bodies stay in private files and are not printed to the log.
cluster_join_request() {
    local expected=$1 output=$2 url=$3 attempt code transport
    shift 3
    for ((attempt = 1; attempt <= N_RETRY; attempt++)); do
        transport=0
        code=$(curl -sS --connect-timeout 5 --max-time 30 -o "$output" \
            -w '%{http_code}' "$@" "$url") || transport=$?
        if [[ $transport -eq 0 && "$code" == "$expected" ]]; then
            return 0
        fi
        info "Cluster join request failed: HTTP ${code:-000}, transport=$transport, expected=$expected, attempt=$attempt/$N_RETRY"
        # Retry transport failures and transient HTTP errors only.
        if [[ "$code" == 404 && "${CLUSTER_JOIN_RETRY_NOT_FOUND:-false}" == true ]]; then
            : # Another group bootstrap may still be creating the target group.
        elif [[ $transport -eq 0 && "$code" != "000" && "$code" != "408" \
              && "$code" != "429" && ! "$code" =~ ^5[0-9][0-9]$ ]]; then
            return 1
        fi
        if ((attempt < N_RETRY)); then sleep "$RETRY_INTERVAL"; fi
    done
    return 1
}

# Print the text of every <tag>value</tag> element, one per line (namespace prefixes allowed).
cluster_join_xml_values() {
    local tag=$1 file=$2
    [[ -r "$file" ]] || return 1
    tr -d '\r\n' < "$file" | grep -oE "<([A-Za-z0-9_-]+:)?${tag}>[^<]*</([A-Za-z0-9_-]+:)?${tag}>" | sed -E 's/<[^>]*>//g'
    return 0
}

# Parse hosts.xml with a real XML parser and print one "host-id<TAB>host-name"
# line per host. Both parsers share one contract: the document must be
# well-formed with no DTD or entity declaration (in any encoding), have a
# <hosts> root and at least one <host>, and each host must have exactly one
# host-id and one host-name that are leaf elements whose text, without
# surrounding XML whitespace, matches [0-9]+ and [A-Za-z0-9_.-]+. MarkLogic
# server images ship either python3 or xmllint (the 12.x ubi9-rootless images
# have xmllint only). Returns 0 valid, 1 missing/malformed, 2 no parser available.
cluster_join_hosts_records() {
    local file=$1
    [[ -r "$file" ]] || return 1
    if command -v python3 >/dev/null 2>&1; then
        cluster_join_hosts_records_python "$file"
    elif command -v xmllint >/dev/null 2>&1; then
        cluster_join_hosts_records_xmllint "$file"
    else
        return 2
    fi
}

cluster_join_hosts_records_python() {
    python3 -c 'import re, sys
import xml.etree.ElementTree as ET
import xml.parsers.expat
def name(e):
    return e.tag.rsplit("}", 1)[-1] if isinstance(e.tag, str) else None
def reject(*args):
    raise ValueError("DTDs and entity declarations are not accepted")
def value(e):
    if len(e) != 0:
        return None
    return (e.text or "").strip(" \t\r\n")
try:
    with open(sys.argv[1], "rb") as f:
        data = f.read()
    # expat reports declarations whatever the document encoding.
    probe = xml.parsers.expat.ParserCreate()
    probe.StartDoctypeDeclHandler = reject
    probe.EntityDeclHandler = reject
    probe.Parse(data, True)
    root = ET.fromstring(data)
except Exception:
    sys.exit(1)
hosts = [h for h in root if name(h) == "host"]
if name(root) != "hosts" or not hosts:
    sys.exit(1)
records = []
for h in hosts:
    ids = [value(c) for c in h if name(c) == "host-id"]
    names = [value(c) for c in h if name(c) == "host-name"]
    if len(ids) != 1 or len(names) != 1 or ids[0] is None or names[0] is None \
            or not re.fullmatch(r"[0-9]+", ids[0]) or not re.fullmatch(r"[A-Za-z0-9_.-]+", names[0]):
        sys.exit(1)
    records.append(ids[0] + "\t" + names[0])
print("\n".join(records))' "$1" 2>/dev/null || return 1
}

# Same contract as the python parser, using xmllint XPath with local-name() so the
# MarkLogic hosts namespace needs no binding.
cluster_join_hosts_records_xmllint() {
    local LC_ALL=C file=$1 debug count i host field id name records=()
    xmllint --nonet --noout "$file" >/dev/null 2>&1 || return 1
    # The debug dump lists a DTD as a "DTD(" child of the document whatever the encoding; text of
    # comments and processing instructions only appears, newline-escaped, after "content=".
    debug=$(xmllint --nonet --debug "$file" 2>/dev/null) || return 1
    [[ $'\n'"$debug" == *$'\n  DTD('* ]] && return 1
    [[ "$(xmllint --nonet --xpath 'local-name(/*)' "$file" 2>/dev/null)" == hosts ]] || return 1
    count=$(xmllint --nonet --xpath 'count(/*/*[local-name()="host"])' "$file" 2>/dev/null) || return 1
    [[ "$count" =~ ^[1-9][0-9]*$ ]] || return 1
    for ((i = 1; i <= count; i++)); do
        host="/*/*[local-name()=\"host\"][$i]"
        for field in host-id host-name; do
            [[ "$(xmllint --nonet --xpath "count($host/*[local-name()=\"$field\"])" "$file" 2>/dev/null)" == 1 ]] || return 1
            [[ "$(xmllint --nonet --xpath "count($host/*[local-name()=\"$field\"]/*)" "$file" 2>/dev/null)" == 0 ]] || return 1
        done
        id=$(xmllint --nonet --xpath "normalize-space($host/*[local-name()=\"host-id\"])" "$file" 2>/dev/null)
        name=$(xmllint --nonet --xpath "normalize-space($host/*[local-name()=\"host-name\"])" "$file" 2>/dev/null)
        [[ "$id" =~ ^[0-9]+$ && "$name" =~ ^[A-Za-z0-9_.-]+$ ]] || return 1
        records+=("$id"$'\t'"$name")
    done
    printf '%s\n' "${records[@]}"
}

# Classify only positive local configuration evidence. A failed HTTP request
# does not imply an unjoined host and must never authorize a rejoin.
cluster_join_local_state() {
    local bootstrap_id=$1 hostname=$2 hosts_file=$3 records rc count own target
    records=$(cluster_join_hosts_records "$hosts_file")
    rc=$?
    if [[ $rc -eq 2 ]]; then
        info "Local membership check: no XML parser (python3 or xmllint) is available to validate $hosts_file" >&2
        return 1
    elif [[ $rc -ne 0 ]]; then
        info "Local membership check: $hosts_file is missing or not a well-formed hosts document" >&2
        return 1
    fi
    count=$(wc -l <<< "$records" | tr -d ' ')
    own=$(cut -f2 <<< "$records" | grep -Fxc -- "$hostname") || true
    target=$(cut -f1 <<< "$records" | grep -Fxc -- "$bootstrap_id") || true
    if [[ "$own" == 1 && "$target" == 1 ]]; then
        echo joined
    elif [[ "$count" == 1 && "$own" == 1 && "$target" == 0 ]]; then
        echo standalone
    else
        info "Local membership check: hosts=$count own-name-matches=$own bootstrap-id-matches=$target expected-name=$hostname local-names=$(cut -f2 <<< "$records" | paste -sd, -)" >&2
        return 1
    fi
}

# Verify a ZIP archive. unzip and python3 check structure and CRCs; images that
# ship neither (MarkLogic 12.x ubi9-rootless) get a structural check (see
# cluster_join_zip_structure_valid), and MarkLogic validates the content again
# when installing it.
# Returns 0 valid, 1 invalid, 2 no validator available.
cluster_join_zip_valid() {
    local file=$1
    if command -v unzip >/dev/null 2>&1; then
        unzip -tqq "$file" >/dev/null 2>&1
    elif command -v python3 >/dev/null 2>&1; then
        python3 -c 'import sys, zipfile
try:
    with zipfile.ZipFile(sys.argv[1]) as z:
        sys.exit(1 if not z.namelist() or z.testzip() is not None else 0)
except Exception:
    sys.exit(1)' "$file" >/dev/null 2>&1
    elif command -v od >/dev/null 2>&1 && command -v tail >/dev/null 2>&1; then
        cluster_join_zip_structure_valid "$file"
    else
        return 2
    fi || return 1
}

# Print the little-endian unsigned integer of $3 bytes at byte offset $2 of hex string $1.
cluster_join_le() {
    local hex=$1 offset=$2 size=$3 value="" i
    for ((i = size - 1; i >= 0; i--)); do
        value+=${hex:$(((offset + i) * 2)):2}
    done
    echo $((16#$value))
}

# Check the layout the ZIP format requires: a local file header at the start, and a complete
# single-disk end-of-central-directory record that ends the file (after its comment) and points
# to a central directory that starts with a central header and ends exactly where the record
# begins. Truncated or concatenated responses fail; entry CRCs are not verified.
cluster_join_zip_structure_valid() {
    local LC_ALL=C file=$1 size window hex i entries cd_size cd_offset comment
    size=$(wc -c < "$file" | tr -d ' ') || return 1
    [[ "$size" =~ ^[0-9]+$ ]] && ((size >= 22)) || return 1
    [[ "$(head -c 4 "$file" | od -An -v -tx1 | tr -d ' \n')" == 504b0304 ]] || return 1
    window=$((size < 65557 ? size : 65557))
    hex=$(tail -c "$window" "$file" | od -An -v -tx1 | tr -d ' \n')
    ((${#hex} == window * 2)) || return 1
    for ((i = window - 22; i >= 0; i--)); do
        [[ "${hex:$((i * 2)):8}" == 504b0506 ]] || continue
        comment=$(cluster_join_le "$hex" $((i + 20)) 2)
        ((i + 22 + comment == window)) || continue
        # Single-disk archives only; ZIP64 markers (0xffff / 0xffffffff) do not pass.
        (($(cluster_join_le "$hex" $((i + 4)) 2) == 0 && $(cluster_join_le "$hex" $((i + 6)) 2) == 0)) || return 1
        entries=$(cluster_join_le "$hex" $((i + 10)) 2)
        ((entries > 0 && entries < 65535 && $(cluster_join_le "$hex" $((i + 8)) 2) == entries)) || return 1
        cd_size=$(cluster_join_le "$hex" $((i + 12)) 4)
        cd_offset=$(cluster_join_le "$hex" $((i + 16)) 4)
        ((cd_size >= 46 * entries && cd_offset + cd_size == size - window + i)) || return 1
        [[ "$(tail -c +$((cd_offset + 1)) "$file" | head -c 4 | od -An -v -tx1 | tr -d ' \n')" == 504b0102 ]] || return 1
        return 0
    done
    return 1
}

# Join has two separate commits: registration on bootstrap and installation
# of the returned ZIP on the joining host. Recover a partial join by repeating
# this supported API sequence with the same host identity; never delete it.
join_cluster_checked() (
    local hostname=$1 work bootstrap_id local_state response_code timestamp
    local hosts_file="${MARKLOGIC_DATA_DIR:-/var/opt/MarkLogic}/hosts.xml"
    [[ "$hostname" =~ ^[a-zA-Z0-9_.-]+$ ]] || { error "Invalid join hostname"; return 1; }
    umask 077
    work=$(mktemp -d) || return 1
    trap 'rm -rf -- "$work"' EXIT
    local tls=()
    [[ "$HTTPS_OPTION" == "-k" ]] && tls=(-k)
    local auth=(--anyauth --user "${MARKLOGIC_ADMIN_USERNAME}:${MARKLOGIC_ADMIN_PASSWORD}")

    cluster_join_request 200 "$work/bootstrap.xml" "$HTTP_PROTOCOL://${MARKLOGIC_BOOTSTRAP_HOST}:8001/admin/v1/server-config" \
        "${auth[@]}" "${tls[@]}" || { error "Cannot verify bootstrap identity"; return 1; }
    bootstrap_id=$(cluster_join_xml_values host-id "$work/bootstrap.xml" | head -n 1)
    [[ "$bootstrap_id" =~ ^[0-9]+$ ]] || { error "Invalid bootstrap identity response"; return 1; }
    local_state=$(cluster_join_local_state "$bootstrap_id" "$hostname" "$hosts_file") || {
        error "Local membership is missing, invalid, or belongs to another cluster; refusing to overwrite it"
        return 1
    }
    if [[ "$local_state" == joined ]]; then
        cluster_join_request 200 "$work/registered.xml" "$HTTP_PROTOCOL://${MARKLOGIC_BOOTSTRAP_HOST}:8002/manage/v2/hosts/${hostname}/properties?format=xml" \
            "${auth[@]}" "${tls[@]}" || { error "Local and bootstrap membership do not agree"; return 1; }
        info "Host membership verified locally and on bootstrap; skipping join"
        return 0
    fi

    info "Local host has not completed cluster join; completing registration and configuration installation"
    CLUSTER_JOIN_RETRY_NOT_FOUND=true cluster_join_request 200 "$work/group.xml" "$HTTP_PROTOCOL://${MARKLOGIC_BOOTSTRAP_HOST}:8002/manage/v2/groups/${MARKLOGIC_GROUP}" \
        "${auth[@]}" "${tls[@]}" || { error "Target group is unavailable"; return 1; }
    cluster_join_request 200 "$work/host.xml" "http://localhost:8001/admin/v1/server-config" \
        "${auth[@]}" -H 'Accept: application/xml' || { error "Cannot export joining host configuration"; return 1; }
    cluster_join_request 200 "$work/cluster.zip" "$HTTP_PROTOCOL://${MARKLOGIC_BOOTSTRAP_HOST}:8001/admin/v1/cluster-config" \
        "${auth[@]}" "${tls[@]}" -X POST --data-urlencode "group=${MARKLOGIC_GROUP}" \
        --data-urlencode "server-config@$work/host.xml" -H 'Content-type: application/x-www-form-urlencoded' || {
        error "Bootstrap registration/configuration download failed; local installation was not attempted"
        return 1
    }
    local zip_rc
    cluster_join_zip_valid "$work/cluster.zip"
    zip_rc=$?
    if [[ $zip_rc -eq 2 ]]; then
        error "No ZIP validator (unzip, python3 or od) is available; refusing to install the response"
        return 1
    elif [[ $zip_rc -ne 0 ]]; then
        error "Bootstrap did not return a valid ZIP configuration; refusing to install the response"
        return 1
    fi
    cluster_join_request 200 "$work/timestamp" "http://localhost:8001/admin/v1/timestamp" \
        "${auth[@]}" || { error "Cannot read pre-join startup timestamp"; return 1; }
    timestamp=$(cat "$work/timestamp")
    cluster_join_request 202 "$work/install-response" "http://localhost:8001/admin/v1/cluster-config" \
        -X POST -H 'Content-type: application/zip' --data-binary "@$work/cluster.zip" || {
        error "Local cluster configuration installation failed; join remains incomplete"
        return 1
    }
    restart_check localhost "$timestamp"
    local_state=$(cluster_join_local_state "$bootstrap_id" "$hostname" "$hosts_file") || return 1
    [[ "$local_state" == joined ]] || { error "Restart completed without installing target cluster membership"; return 1; }
    info "Cluster join completed and local membership verified"
)
