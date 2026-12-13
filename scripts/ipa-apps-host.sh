#!/usr/bin/env bash
# Prepares FreeIPA for the host names of apps and reports (PLATFORM_APPS_URL, see
# docs/admin.md): the DNS entry *.<apps host> and permission for miniHost's machine
# to request a certificate for it. Run it once, on that machine, as an IPA admin:
#
#   kinit admin
#   scripts/ipa-apps-host.sh apps.example.org 192.0.2.10
#   kdestroy
#
# The address is the one where nginx answers. To run it on another machine, add the
# full name of miniHost's as a third argument. What exists already is left alone, so
# running it again does no harm.
set -euo pipefail
if (($# < 2 || $# > 3)); then echo "usage: $0 <apps host> <IPv4 address> [<miniHost's machine>]" >&2; exit 2; fi
host=$1 address=$2 me=${3:-$(hostname -f)}
label=${host%%.*} zone=${host#*.}
profile=minihostApps acl=minihost_apps

# step <what> <command that succeeds if it is done already> -- <command that does it>
step() {
  local what=$1 check=(); shift
  while [[ $1 != -- ]]; do check+=("$1"); shift; done; shift
  if "${check[@]}" >/dev/null 2>&1; then echo "exists: $what"; return; fi
  echo "adding: $what"; "$@" >/dev/null
}
member() { ipa caacl-show "$acl" --all --raw | grep -qi -- "$1"; }

# FreeIPA has no wildcard certificates by default. The profile is the normal one
# for servers, except for the names: those that it makes from the requested one
# instead of those in the request.
import_profile() ( # in a subshell, for the trap
  dir=$(mktemp -d); trap 'rm -rf "$dir"' EXIT
  ipa certprofile-show caIPAserviceCert --out "$dir/server.cfg" >/dev/null
  awk -v id="$profile" '
    BEGIN { set = "policyset.serverCertSet." }
    /^#/ || /^profileId=/ { next }
    { line[++n] = $0 }
    # the parts that set the alternative names are replaced
    index($0, set) == 1 && /class_id=commonNameToSANDefaultImpl$|class_id=subjectAltNameExtDefaultImpl$|userExtOID=2\.5\.29\.17$/ {
      split(substr($0, length(set) + 1), part, "."); drop[part[1]] = 1 }
    END {
      print "profileId=" id
      for (i = 1; i <= n; i++) {
        l = line[i]
        if (index(l, set "list=") == 1) {
          m = split(substr(l, length(set "list=") + 1), old, ","); out = ""; new = 1
          for (j = 1; j <= m; j++) { if (old[j] + 0 >= new) new = old[j] + 1; if (!(old[j] in drop)) out = out old[j] "," }
          print set "list=" out new; found++; continue
        }
        if (index(l, set) == 1) { split(substr(l, length(set) + 1), part, "."); if (part[1] in drop) continue }
        if (index(l, "default.params.name=CN=$request.req_subject_name.cn$")) { sub(/CN=/, "CN=*.", l); found++ }
        print l
      }
      p = set new "."
      print p "constraint.class_id=noConstraintImpl"; print p "constraint.name=No Constraint"
      print p "default.class_id=subjectAltNameExtDefaultImpl"; print p "default.name=Subject Alternative Name Extension Default"
      print p "default.params.subjAltNameNumGNs=2"
      print p "default.params.subjAltExtGNEnable_0=true"; print p "default.params.subjAltExtType_0=DNSName"
      print p "default.params.subjAltExtPattern_0=*.$request.req_subject_name.cn$"
      print p "default.params.subjAltExtGNEnable_1=true"; print p "default.params.subjAltExtType_1=DNSName"
      print p "default.params.subjAltExtPattern_1=$request.req_subject_name.cn$"
      if (found != 2) { print "unexpected content of the profile caIPAserviceCert" > "/dev/stderr"; exit 1 }
    }' "$dir/server.cfg" > "$dir/$profile.cfg"
  ipa certprofile-import "$profile" --file "$dir/$profile.cfg" --desc "Wildcard for the apps of miniHost" --store=TRUE
)

if ! ipa ping >/dev/null; then echo "No access to FreeIPA: run kinit admin first." >&2; exit 1; fi
# another machine, like the IPA server, would get a permission that it can't use
addresses=$(if [[ $me == "$(hostname -f)" ]]; then hostname -I; else getent ahostsv4 "$me"; fi || true)
if ! grep -qwF "$address" <<<"$addresses"; then
  echo "$address isn't an address of $me. Run this on miniHost's machine, or name it as the third argument." >&2; exit 1
fi
echo "The certificate will be for *.$host on $me."

step "DNS entry *.$host" ipa dnsrecord-show "$zone" "*.$label" -- ipa dnsrecord-add "$zone" "*.$label" --a-rec="$address"
step "host $host" ipa host-show "$host" -- ipa host-add "$host" --force
step "service HTTP/$host" ipa service-show "HTTP/$host" -- ipa service-add "HTTP/$host" --force
managed() { ipa service-show "HTTP/$host" --all --raw | grep -qi "managedby: fqdn=$me,"; }
step "$me may request its certificate" managed -- ipa service-add-host "HTTP/$host" --hosts="$me"
step "certificate profile $profile" ipa certprofile-show "$profile" -- import_profile
# only this service may use the profile
step "rule $acl" ipa caacl-show "$acl" -- ipa caacl-add "$acl" --desc="Wildcard certificate for the apps of miniHost"
step "  the profile" member "ipamembercertprofile: cn=$profile," -- ipa caacl-add-profile "$acl" --certprofiles="$profile"
step "  the CA" member "ipamemberca: cn=ipa," -- ipa caacl-add-ca "$acl" --cas=ipa
step "  the service" member "memberservice: krbprincipalname=HTTP/$host@" -- ipa caacl-add-service "$acl" --services="HTTP/$host"
echo "Done. The next step is the certificate, see docs/admin.md."
