#!/bin/sh
# Exercise static Ethernet and wireless DHCP using isolated veth pairs.
set -eu
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test -race -c -o "$work/nmlite.test" ./pkg/nmlite
touch "$work/hostname" "$work/hosts" "$work/resolv.conf"
bwrap --unshare-user --uid 0 --gid 0 --unshare-uts --hostname q1-test \
    --unshare-net --unshare-pid --die-with-parent --cap-add CAP_NET_ADMIN --cap-add CAP_NET_RAW \
    --cap-add CAP_NET_BIND_SERVICE --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp \
    --ro-bind "$work/nmlite.test" /tmp/nmlite.test --bind "$work/hostname" /etc/hostname \
    --bind "$work/hosts" /etc/hosts --bind "$work/resolv.conf" /etc/resolv.conf \
    --setenv JETKVM_ISOLATED_NETWORK q1-test -- /tmp/nmlite.test -test.v -test.run '^TestIsolatedDualInterface$'

# Verify the deterministic eth0 MAC derivation used in rcS when the kernel assigns a random MAC.
derive_mac() {
    printf '%s\n' "$1" | awk '/^[0-9a-fA-F]{10,}$/ { s=tolower(substr($0, length($0)-9, 10)); printf "02:%s:%s:%s:%s:%s\n", substr(s,1,2), substr(s,3,2), substr(s,5,2), substr(s,7,2), substr(s,9,2) }'
}
mac_a=$(derive_mac "001122aabbccddee")
mac_b=$(derive_mac "001122AABBCCDDEE")
[ "$mac_a" = "02:aa:bb:cc:dd:ee" ] && [ "$mac_a" = "$mac_b" ]
[ -z "$(derive_mac "short")" ]
[ -z "$(derive_mac "not-hex-serial!!")" ]
grep -q 'addr_assign_type' tools/q1pro-image/rcS
grep -q '?\[2367abefABEF\]:\*' tools/q1pro-image/rcS
is_local_mac() {
    case "$1" in
        ?[2367abefABEF]:*) return 0 ;;
        *) return 1 ;;
    esac
}
is_local_mac "f6:83:a5:71:ae:42"
is_local_mac "fe:fa:57:dd:7f:9e"
! is_local_mac "8c:ae:db:2c:85:79"
! is_local_mac "54:3a:d6:83:a9:86"
echo "PASS deterministic eth0 MAC derivation"
