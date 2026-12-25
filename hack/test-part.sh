#!/usr/bin/env bash
# One part of the unit tests, for CI (.github/workflows/test.yml).
#
# usage: hack/test-part.sh N/OF    part N of the tests of internal/controller
#        hack/test-part.sh rest    the tests of every other package
#
# The tests of internal/controller (envtest) take longer than all the others
# together, and one package's tests run one after the other. So its tests are
# dealt out like cards, in the order of `go test -list`: a new test is in one
# part by itself, and tests that stand next to each other, often the slow ones
# of one file, land in different parts. `make test` runs them all in one go.
#
# -count=1: CI restores the build cache, and an old result is not a run.
#
# Environment: KUBEBUILDER_ASSETS (make test-part sets it), TEST_TIMEOUT.
set -euo pipefail

usage="usage: hack/test-part.sh N/OF|rest"
part=${1:?$usage}
timeout=${TEST_TIMEOUT:-35m}
package=./internal/controller

if [ "$part" = rest ]; then
    packages=$(go list ./... | grep -v /test/ | grep -v '/internal/controller$')
    # shellcheck disable=SC2086  # one word per package
    exec go test $packages -count=1 -timeout "$timeout"
fi

if ! [[ $part =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] ||
    [ "${BASH_REMATCH[1]}" -gt "${BASH_REMATCH[2]}" ]; then
    echo "$usage: not a part: $part" >&2
    exit 2
fi
n=${BASH_REMATCH[1]} of=${BASH_REMATCH[2]}
# Without it the envtest tests skip themselves, and the part would be green
# with half of its tests not run.
: "${KUBEBUILDER_ASSETS:?the folder of the envtest binaries (make test-part sets it)}"
[ -x "$KUBEBUILDER_ASSETS/kube-apiserver" ] || {
    echo "no kube-apiserver in KUBEBUILDER_ASSETS: $KUBEBUILDER_ASSETS" >&2
    exit 1
}

listed=$(go test -list . "$package")
all=$(grep -E '^(Test|Example|Fuzz)' <<<"$listed")
mine=$(awk -v n="$n" -v of="$of" 'NR % of == n % of' <<<"$all")
if [ -z "$mine" ]; then
    echo "part $part of $package has no test" >&2
    exit 1
fi
echo "part $part: $(wc -l <<<"$mine") of the $(wc -l <<<"$all") tests of $package"
exec go test "$package" -count=1 -timeout "$timeout" -run "^($(paste -sd'|' <<<"$mine"))\$" "${@:2}"
