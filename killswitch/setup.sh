#!/bin/sh
# gcost billing kill switch: a thin wrapper around OpenTofu (killswitch/tofu). See
# killswitch/README.md (Setup) and killswitch/IMPORT.md (adopting the gcloud-made setup).
#
#   sh killswitch/setup.sh [plan|apply|destroy] [options]     plan is the default; nothing changes
#
#   --arm | --disarm      KILL_MODE armed (unlinks billing) or dry-run (only logs and alerts)
#   --test PROJECT        add a THROWAWAY project: a $0.01 budget, on the service's list
#   --remove-test PROJECT take it off again
#   --build               build the service's image (gcloud builds submit) and use it
#   --image IMAGE         use this image (e.g. the live one, when adopting)
#   --adopt               import the live resources setup.sh's gcloud version made (IMPORT.md)
#   --fresh               allow apply with no state: a first setup, nothing live yet
#   --tfvars FILE         settings (default ~/.config/gcost/killswitch.tfvars; never in the repo)
#
# apply and destroy show OpenTofu's plan and ask before changing anything. Mode, image and test
# projects are remembered (in ~/.config/gcost/killswitch/wrapper.tfvars.json) only after an
# apply succeeds, so a later plain apply keeps them.
set -eu

TOFU_VERSION=1.13.1 # also in tofu/versions.tf and .github/workflows/ci.yml

repo=$(cd "$(dirname "$0")/.." && pwd)
cfg="${XDG_CONFIG_HOME:-$HOME/.config}/gcost"
tfvars="$cfg/killswitch.tfvars"
dir="$cfg/killswitch" # state, wrapper settings and OpenTofu's working files: outside the repo
state="$dir/terraform.tfstate"
wrapper="$dir/wrapper.tfvars.json"

action=plan
mode='' image='' build=0 adopt=false fresh=0 add_test='' rm_test=''
need() { [ $# -ge 2 ] || { echo "$1 needs a value" >&2; exit 2; }; }
while [ $# -gt 0 ]; do
	case $1 in
	plan | apply | destroy) action=$1 ;;
	--arm) mode=armed ;;
	--disarm) mode=dry-run ;;
	--test) need "$@"; add_test=$2; shift ;;
	--remove-test) need "$@"; rm_test=$2; shift ;;
	--build) build=1 ;;
	--image) need "$@"; image=$2; shift ;;
	--adopt) adopt=true ;;
	--fresh) fresh=1 ;;
	--tfvars) need "$@"; tfvars=$2; shift ;;
	-h | --help) sed -n '2,20p' "$0"; exit 0 ;;
	*) echo "unknown argument: $1 (see --help)" >&2; exit 2 ;;
	esac
	shift
done

command -v tofu >/dev/null 2>&1 || {
	echo "OpenTofu $TOFU_VERSION is needed: https://opentofu.org/docs/intro/install/ (see killswitch/README.md, Setup)" >&2
	exit 2
}
have=$(tofu version | sed -n '1s/^OpenTofu v//p')
[ "$have" = "$TOFU_VERSION" ] || { echo "OpenTofu $TOFU_VERSION is needed; this is ${have:-not OpenTofu}" >&2; exit 2; }
[ -f "$tfvars" ] || { echo "no settings file $tfvars (killswitch/README.md, Setup)" >&2; exit 2; }

setting() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p" "$tfvars" | head -n 1; }
# remembered KEY: a value from the wrapper's own file (written below, one key a line).
remembered() {
	[ -f "$wrapper" ] || return 0
	case $1 in
	test_projects) sed -n 's/^  "test_projects": \[\(.*\)\]$/\1/p' "$wrapper" | tr -d '" ' ;;
	*) sed -n "s/^  \"$1\": \"\\(.*\\)\",\$/\\1/p" "$wrapper" ;;
	esac
}

# What this run uses: the remembered settings, changed by this run's flags.
[ -n "$mode" ] || mode=$(remembered mode)
[ -n "$mode" ] || mode=dry-run
[ -n "$image" ] || image=$(remembered image)
tests=$(remembered test_projects)
if [ -n "$add_test" ]; then
	echo "Test on a THROWAWAY project: if the service is armed, $add_test loses billing within hours."
	case ",$tests," in *",$add_test,"*) ;; *) tests=${tests:+$tests,}$add_test ;; esac
fi
if [ -n "$rm_test" ]; then
	tests=$(printf '%s' "$tests" | tr ',' '\n' | grep -vx "$rm_test" | paste -sd, - || true)
fi
tests_hcl=$(printf '%s' "$tests" | sed 's/[^,][^,]*/"&"/g')

mkdir -p "$dir"
export TF_DATA_DIR="$dir/.terraform"
tf() { tofu -chdir="$repo/killswitch/tofu" "$@"; }
tf init -input=false -backend-config="path=$state" >/dev/null

if [ "$action" != plan ] && [ ! -s "$state" ] && [ "$adopt" = false ] && [ "$fresh" = 0 ]; then
	echo "No state at $state. If the kill switch is already set up (by gcloud), adopt it: killswitch/IMPORT.md (--adopt)." >&2
	echo "If nothing is set up yet, add --fresh. Without either, apply could create a second set of budgets." >&2
	exit 2
fi
[ "$adopt" = false ] || [ "$build" = 0 ] || { echo "--adopt imports the live image (--image); build after the import" >&2; exit 2; }

set -- -input=true -var-file="$tfvars" -var="mode=$mode" -var="image=$image" -var="test_projects=[$tests_hcl]" -var="adopt=$adopt"

if [ "$build" = 1 ] && [ "$action" = apply ] && [ ! -s "$state" ]; then
	# A first setup: the build needs the guard project, its APIs and the image repository.
	echo "First, what the build needs: the guard project, its billing link, the APIs and the image repository"
	tf apply "$@" -target=google_project.guard -target=google_billing_project_info.guard \
		-target=google_project_service.api -target=google_artifact_registry_repository.images
fi
if [ "$build" = 1 ]; then
	guard=$(setting guard)
	region=$(setting region)
	region=${region:-us-central1}
	[ -n "$guard" ] || { echo "guard isn't set in $tfvars" >&2; exit 2; }
	tag=$(git -C "$repo" rev-parse --short=12 HEAD)
	git -C "$repo" diff --quiet HEAD -- . || tag="$tag-dirty-$(date +%s)"
	image="$region-docker.pkg.dev/$guard/cloud-run-source-deploy/killswitch:$tag"
	echo "Building $image (Cloud Build, about 3 minutes, inside its free tier)"
	# From the repository root, so .gcloudignore keeps the upload to the service's own files. The
	# regional bucket keeps the uploaded source in the region (Cloud Storage's free tier is regional).
	(cd "$repo" && gcloud builds submit --project="$guard" --region="$region" \
		--default-buckets-behavior=regional-user-owned-bucket \
		--pack="image=$image,env=GOOGLE_BUILDABLE=./killswitch" --quiet .)
	set -- "$@" -var="image=$image" # replaces the earlier image (the last -var wins)
fi

case $action in
plan) tf plan "$@" ;;
destroy) tf destroy "$@" ;;
apply)
	tf apply "$@"
	{
		printf '{\n'
		printf '  "mode": "%s",\n' "$mode"
		printf '  "image": "%s",\n' "$image"
		printf '  "test_projects": [%s]\n' "$tests_hcl"
		printf '}\n'
	} >"$wrapper"
	[ -z "$add_test" ] || echo "Watch: gcloud run services logs read killswitch --region=REGION --project=GUARD"
	;;
esac
