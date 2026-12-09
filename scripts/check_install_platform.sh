#!/bin/bash
# Copyright the Hyperledger Fabric contributors. All rights reserved.
#
# SPDX-License-Identifier: Apache-2.0

# Checks the platform selected by install-fabric.sh and bootstrap.sh, using
# stubbed uname and curl commands (no network access).

set -uo pipefail

SCRIPTS_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
TMP_DIR=$(mktemp -d)
trap 'rm -rf "${TMP_DIR:?}"' EXIT

mkdir -p "${TMP_DIR}/bin" "${TMP_DIR}/empty"
tar czf "${TMP_DIR}/empty.tgz" -C "${TMP_DIR}/empty" .

cat > "${TMP_DIR}/bin/uname" <<'EOF'
#!/bin/bash
if [ "${1:-}" = "-m" ]; then echo "${STUB_UNAME_M}"; else echo "${STUB_UNAME_S}"; fi
EOF

# Records each requested URL. URLs matching STUB_MISSING are treated as missing release assets.
cat > "${TMP_DIR}/bin/curl" <<EOF
#!/bin/bash
url="\${@: -1}"
echo "\${url##*/}" >> "\${STUB_LOG}"
if [ -n "\${STUB_MISSING:-}" ] && [[ "\${url}" == *\${STUB_MISSING}* ]]; then
    exit 22
fi
cat "${TMP_DIR}/empty.tgz"
EOF
chmod +x "${TMP_DIR}/bin/uname" "${TMP_DIR}/bin/curl"

FAILED=0

# check <script> <uname -s> <uname -m> <missing asset pattern> <expected exit> <expected downloads...>
check() {
    local script=$1 uname_s=$2 uname_m=$3 missing=$4 want_rc=$5
    shift 5
    local want="$*"
    local work="${TMP_DIR}/work"
    mkdir -p "${work}"
    : > "${TMP_DIR}/log"

    local args=(binary)
    [ "${script}" = "bootstrap.sh" ] && args=(-d -s)

    (cd "${work}" && PATH="${TMP_DIR}/bin:${PATH}" STUB_UNAME_S="${uname_s}" STUB_UNAME_M="${uname_m}" \
        STUB_MISSING="${missing}" STUB_LOG="${TMP_DIR}/log" \
        bash "${SCRIPTS_DIR}/${script}" "${args[@]}" > /dev/null 2>&1)
    local rc=$?
    local got
    got=$(sed -e 's/^hyperledger-//' -e 's/-[0-9][0-9.]*\.tar\.gz$//' "${TMP_DIR}/log" | tr '\n' ' ' | sed 's/ $//')

    if [ "${rc}" -ne "${want_rc}" ] || [ "${got}" != "${want}" ]; then
        echo "FAIL: ${script} uname=${uname_s}/${uname_m} missing='${missing}'"
        echo "      want exit ${want_rc}: ${want}"
        echo "      got  exit ${rc}: ${got}"
        FAILED=1
    else
        echo "ok:   ${script} uname=${uname_s}/${uname_m} missing='${missing}' -> ${got}"
    fi
}

echo "Checking install script platform selection ..."
for script in install-fabric.sh bootstrap.sh; do
    check "${script}" Linux x86_64 "" 0 fabric-linux-amd64 fabric-ca-linux-amd64
    check "${script}" Linux aarch64 "" 0 fabric-linux-arm64 fabric-ca-linux-arm64
    check "${script}" Darwin arm64 "" 0 fabric-darwin-arm64 fabric-ca-darwin-arm64
    check "${script}" MINGW64_NT-10.0-19045 x86_64 "" 0 fabric-windows-amd64 fabric-ca-windows-amd64
    # Git Bash (x64) on Windows ARM64
    check "${script}" MINGW64_NT-10.0-26100-ARM64 x86_64 "" 0 fabric-windows-arm64 fabric-ca-windows-amd64
    check "${script}" MINGW64_NT-10.0-26100 aarch64 "" 0 fabric-windows-arm64 fabric-ca-windows-amd64
    check "${script}" MSYS_NT-10.0-26100-ARM64 x86_64 "" 0 fabric-windows-arm64 fabric-ca-windows-amd64
    check "${script}" MSYS_NT-10.0-26100 aarch64 "" 0 fabric-windows-arm64 fabric-ca-windows-amd64
    check "${script}" CYGWIN_NT-10.0-19045 x86_64 "" 0 fabric-windows-amd64 fabric-ca-windows-amd64
    check "${script}" CYGWIN_NT-10.0-26100-ARM64 x86_64 "" 0 fabric-windows-arm64 fabric-ca-windows-amd64
    # release without a windows-arm64 asset falls back to windows-amd64
    check "${script}" MINGW64_NT-10.0-26100-ARM64 x86_64 fabric-windows-arm64 0 fabric-windows-arm64 fabric-windows-amd64 fabric-ca-windows-amd64
    # failed downloads exit non-zero
    check "${script}" Linux x86_64 fabric-linux 1 fabric-linux-amd64
    check "${script}" Linux x86_64 fabric-ca-linux 1 fabric-linux-amd64 fabric-ca-linux-amd64
    check "${script}" MINGW64_NT-10.0-26100-ARM64 x86_64 fabric-windows 1 fabric-windows-arm64 fabric-windows-amd64
done

if [ "${FAILED}" -ne 0 ]; then
    echo "Install script platform selection checks failed"
    exit 1
fi
