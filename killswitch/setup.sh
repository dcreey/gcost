#!/bin/sh
# gcost billing kill switch: sets up (or removes) budgets, a Pub/Sub topic, a Cloud Run service and
# a Cloud Scheduler job that unlink billing from a project that runs away. See killswitch/README.md.
#
# It PLANS by default: every gcloud command it would run is printed, numbered and explained, and
# nothing runs. Add --apply to run them; it stops at the first failure.
#
#   sh killswitch/setup.sh [--config FILE] [settings] [--apply]
#   sh killswitch/setup.sh --remove [--apply]
#   ... --from N  resume a failed --apply at step N (earlier steps are skipped; reads still run)
#   sh killswitch/setup.sh --arm | --disarm [--apply]
#   sh killswitch/setup.sh --test PROJECT [--apply]  |  --remove-test PROJECT [--apply]
#
# Settings (flags, or KS_* lines in the config file, default ~/.config/gcost/killswitch.env):
#   --billing-account ID   KS_BILLING_ACCOUNT  the billing account (never commit it)
#   --guard PROJECT        KS_GUARD            the project the service runs in (never switched off)
#   --create-guard         KS_CREATE_GUARD=1   create the guard project (else it must exist)
#   --projects P1,P2,...   KS_PROJECTS         the projects it may switch off
#   --project-amount N     KS_PROJECT_AMOUNT   each project's monthly budget (default 10)
#   --total-amount N       KS_TOTAL_AMOUNT     the billing account's monthly budget (default 25)
#   --currency CUR         KS_CURRENCY         the billing account's currency (default USD)
#   --region REGION        KS_REGION           where the service runs (default us-central1)
#   --check-interval D     KS_CHECK_INTERVAL   how often the usage check runs (default 15m)
set -eu

repo=$(cd "$(dirname "$0")/.." && pwd)
config="${XDG_CONFIG_HOME:-$HOME/.config}/gcost/killswitch.env"

# The config file first (--config names another), then flags.
prev_config=no
for a in "$@"; do
	if [ "$prev_config" = yes ]; then config=$a; fi
	prev_config=no
	case $a in
	--config) prev_config=yes ;;
	--config=*) config=${a#--config=} ;;
	esac
done
if [ -f "$config" ]; then
	# shellcheck disable=SC1090
	. "$config"
fi

BA=${KS_BILLING_ACCOUNT:-}
G=${KS_GUARD:-}
CREATE_GUARD=${KS_CREATE_GUARD:-0}
PROJECTS=${KS_PROJECTS:-}
PAMOUNT=${KS_PROJECT_AMOUNT:-10}
TAMOUNT=${KS_TOTAL_AMOUNT:-25}
CUR=${KS_CURRENCY:-USD}
R=${KS_REGION:-us-central1}
INTERVAL=${KS_CHECK_INTERVAL:-15m}
MODE=setup
APPLY=0
TARGET=

need() { [ $# -ge 2 ] || { echo "$1 needs a value" >&2; exit 2; }; }
while [ $# -gt 0 ]; do
	case $1 in
	--apply) APPLY=1 ;;
	--from) FROM=$2; shift ;;
	--config) need "$@"; shift ;;
	--config=*) ;;
	--billing-account) need "$@"; BA=$2; shift ;;
	--guard) need "$@"; G=$2; shift ;;
	--create-guard) CREATE_GUARD=1 ;;
	--projects) need "$@"; PROJECTS=$2; shift ;;
	--project-amount) need "$@"; PAMOUNT=$2; shift ;;
	--total-amount) need "$@"; TAMOUNT=$2; shift ;;
	--currency) need "$@"; CUR=$2; shift ;;
	--region) need "$@"; R=$2; shift ;;
	--check-interval) need "$@"; INTERVAL=$2; shift ;;
	--remove) MODE=remove ;;
	--arm) MODE=arm ;;
	--disarm) MODE=disarm ;;
	--test) need "$@"; MODE="test"; TARGET=$2; shift ;;
	--remove-test) need "$@"; MODE=remove-test; TARGET=$2; shift ;;
	-h | --help) sed -n '2,25p' "$0"; exit 0 ;;
	*) echo "unknown argument: $1 (see --help)" >&2; exit 2 ;;
	esac
	shift
done

[ -n "$BA" ] || { echo "the billing account is missing (--billing-account or KS_BILLING_ACCOUNT)" >&2; exit 2; }
[ -n "$G" ] || { echo "the guard project is missing (--guard or KS_GUARD)" >&2; exit 2; }
case ",$PROJECTS," in *",$G,"*) echo "the guard project $G can't be one of the projects it switches off" >&2; exit 2 ;; esac
[ -n "$PROJECTS" ] || [ "$MODE" = remove ] || { echo "no projects (--projects or KS_PROJECTS)" >&2; exit 2; }

# The schedule: every N minutes (N divides 60) or every N hours.
case $INTERVAL in
*m) n=${INTERVAL%m}; SCHEDULE="*/$n * * * *" ;;
*h) n=${INTERVAL%h}; SCHEDULE="0 */$n * * *" ;;
*) echo "--check-interval: use minutes or hours, e.g. 15m or 1h" >&2; exit 2 ;;
esac

SERVICE=killswitch
TOPIC=killswitch-budgets
DLT=killswitch-dead-letter
SUB=killswitch-push
DLSUB=killswitch-dead-letter-hold
JOB=killswitch-check
REPO=cloud-run-source-deploy
SA_RUN=killswitch-run@$G.iam.gserviceaccount.com
SA_INV=killswitch-invoker@$G.iam.gserviceaccount.com
PREFIX=gcost-killswitch
PROJECT_ROLES="roles/billing.projectManager roles/browser roles/monitoring.viewer"

cd "$repo" # gcloud runs from the repository root (--source=., the cleanup policy file)
n=0
# quote prints arguments so they can be pasted into a shell.
quote() {
	out=
	for a in "$@"; do
		case $a in
		*[!A-Za-z0-9_./:=@,%+-]* | '') a="'$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'" ;;
		esac
		out="$out $a"
	done
	printf '%s' "${out# }"
}
# step EXPLANATION CMD...: print it; with --apply, run it and stop on failure.
step() {
	n=$((n + 1))
	printf '%d. %s\n   %s\n' "$n" "$1" "$(shift; quote "$@")"
	shift
	if [ "$n" -lt "${FROM:-1}" ]; then
		echo "   (skipped: --from $FROM)"
		return 0
	fi
	if [ "$APPLY" = 1 ]; then
		"$@" || { echo "step $n failed; stopping (nothing after it ran). Fix it, then rerun with --from $n" >&2; exit 1; }
	fi
}
# capture VAR PLACEHOLDER EXPLANATION CMD...: like step, keeping the output in VAR (the
# placeholder when only planning).
# shellcheck disable=SC2034
capture() {
	var=$1 ph=$2
	shift 2
	n=$((n + 1))
	# shellcheck disable=SC2016
	printf '%d. %s\n   %s=$(%s)\n' "$n" "$1" "$var" "$(shift; quote "$@")"
	shift
	if [ "$APPLY" = 1 ]; then
		val=$("$@") || { echo "step $n failed; stopping" >&2; exit 1; }
	else
		val=$ph
	fi
	eval "$var=\$val"
}
each_project() { # each_project FUNC: FUNC P for every listed project
	old_ifs=$IFS
	IFS=,
	for p in $PROJECTS; do
		IFS=$old_ifs
		"$1" "$p"
		IFS=,
	done
	IFS=$old_ifs
}

envvars() { printf '^@^KILL_MODE=%s@GUARD_PROJECT=%s@PROJECTS=%s@PROJECT_BUDGET=%s@CHECK_INTERVAL=%s' "$1" "$G" "$2" "$PAMOUNT" "$INTERVAL"; }

grant() {
	for role in $PROJECT_ROLES; do
		step "Let the service account act on $1: $role (see README, Permissions)" \
			gcloud projects add-iam-policy-binding "$1" --member="serviceAccount:$SA_RUN" --role="$role" --condition=None --quiet
	done
}
ungrant() {
	for role in $PROJECT_ROLES; do
		step "Take $role on $1 back from the service account" \
			gcloud projects remove-iam-policy-binding "$1" --member="serviceAccount:$SA_RUN" --role="$role" --condition=None --quiet
	done
}
budget() { # budget PROJECT AMOUNT
	step "Monthly budget of $2 $CUR for $1: emails at 50% and 90%, the service acts at 100%" \
		gcloud billing budgets create --billing-project="$G" --billing-account="$BA" --display-name="$PREFIX: $1" \
		--budget-amount="$2$CUR" --calendar-period=month --filter-projects="projects/$1" \
		--credit-types-treatment=exclude-all-credits \
		--threshold-rule=percent=0.5 --threshold-rule=percent=0.9 --threshold-rule=percent=1.0 \
		--notifications-rule-pubsub-topic="projects/$G/topics/$TOPIC"
}
project_budget() { budget "$1" "$PAMOUNT"; }

delete_budgets() { # delete_budgets FILTER
	capture BUDGETS "billingAccounts/$BA/budgets/BUDGET_ID" "Find the kill switch's budgets ($1)" \
		gcloud billing budgets list --billing-project="$G" --billing-account="$BA" --filter="displayName~'^$1'" --format='value(name)'
	for b in $BUDGETS; do
		step "Delete budget $b" gcloud billing budgets delete --billing-project="$G" "$b" --quiet
	done
}

case $MODE in
setup)
	[ "$APPLY" = 1 ] || echo "Plan only: nothing runs. Add --apply to run these commands, in order."
	if [ "$CREATE_GUARD" = 1 ]; then
		step "Create the guard project, which runs the kill switch and is never switched off" \
			gcloud projects create "$G" --name="gcost kill switch"
	fi
	step "Link the guard project to the billing account (it uses only free tiers; see README, Running cost)" \
		gcloud billing projects link "$G" --billing-account="$BA"
	step "Turn on the APIs it needs (enabling an API is free)" \
		gcloud services enable billingbudgets.googleapis.com cloudbilling.googleapis.com pubsub.googleapis.com \
		run.googleapis.com cloudbuild.googleapis.com artifactregistry.googleapis.com iam.googleapis.com \
		monitoring.googleapis.com cloudscheduler.googleapis.com --project="$G"
	capture PROJECT_NUMBER PROJECT_NUMBER "Read the guard project's number (for the Pub/Sub service agent)" \
		gcloud projects describe "$G" --format='value(projectNumber)'
	step "The service's own identity: it reads billing and usage and unlinks billing" \
		gcloud iam service-accounts create killswitch-run --project="$G" --display-name="gcost kill switch"
	step "The identity Pub/Sub and Scheduler use to call the service (and nothing else)" \
		gcloud iam service-accounts create killswitch-invoker --project="$G" --display-name="gcost kill switch invoker"
	each_project grant
	step "Billing Account Viewer for the service account: Google lists it for disabling billing (read-only)" \
		gcloud billing accounts add-iam-policy-binding "$BA" --member="serviceAccount:$SA_RUN" --role=roles/billing.viewer
	step "The topic budgets publish to" gcloud pubsub topics create "$TOPIC" --project="$G"
	step "A dead-letter topic for messages the service can't take after 5 tries" \
		gcloud pubsub topics create "$DLT" --project="$G"
	step "Keep dead letters 7 days to look at (a pull subscription; nothing reads it automatically)" \
		gcloud pubsub subscriptions create "$DLSUB" --topic="$DLT" --project="$G" --message-retention-duration=7d
	step "The image repository for the service" \
		gcloud artifacts repositories create "$REPO" --repository-format=docker --location="$R" --project="$G"
	step "Keep only the last 2 images, so storage stays inside the free 0.5 GB" \
		gcloud artifacts repositories set-cleanup-policies "$REPO" --location="$R" --project="$G" \
		--policy=killswitch/cleanup-policy.json --no-dry-run
	step "Build and deploy the service: private, at most 1 instance, none when idle, the smallest size, in dry-run" \
		gcloud run deploy "$SERVICE" --source=. --region="$R" --project="$G" \
		--set-build-env-vars=GOOGLE_BUILDABLE=./killswitch --service-account="$SA_RUN" --no-allow-unauthenticated \
		--min-instances=0 --max-instances=1 --cpu=0.08 --memory=128Mi --concurrency=1 --timeout=120 \
		--set-env-vars="$(envvars dry-run "$PROJECTS")" --quiet
	capture URL https://SERVICE_URL "Read the service's address" \
		gcloud run services describe "$SERVICE" --region="$R" --project="$G" --format='value(status.url)'
	step "Only the invoker may call the service" \
		gcloud run services add-iam-policy-binding "$SERVICE" --region="$R" --project="$G" \
		--member="serviceAccount:$SA_INV" --role=roles/run.invoker
	step "Push budget messages to the service with the invoker's OIDC token; 5 tries, then dead letter" \
		gcloud pubsub subscriptions create "$SUB" --topic="$TOPIC" --project="$G" --push-endpoint="$URL/" \
		--push-auth-service-account="$SA_INV" --ack-deadline=60 --dead-letter-topic="$DLT" \
		--max-delivery-attempts=5 --min-retry-delay=10s --max-retry-delay=600s
	step "Let Pub/Sub's service agent move failed messages to the dead-letter topic" \
		gcloud pubsub topics add-iam-policy-binding "$DLT" --project="$G" \
		--member="serviceAccount:service-$PROJECT_NUMBER@gcp-sa-pubsub.iam.gserviceaccount.com" --role=roles/pubsub.publisher
	step "... and take them off the push subscription" \
		gcloud pubsub subscriptions add-iam-policy-binding "$SUB" --project="$G" \
		--member="serviceAccount:service-$PROJECT_NUMBER@gcp-sa-pubsub.iam.gserviceaccount.com" --role=roles/pubsub.subscriber
	step "The usage check, every $INTERVAL, with the invoker's OIDC token (1 job; 3 are free per billing account)" \
		gcloud scheduler jobs create http "$JOB" --location="$R" --project="$G" --schedule="$SCHEDULE" \
		--uri="$URL/check" --http-method=POST --oidc-service-account-email="$SA_INV" --oidc-token-audience="$URL" \
		--attempt-deadline=120s --max-retry-attempts=0
	each_project project_budget
	# The total budget covers the whole billing account: no project filter.
	step "Monthly budget of $TAMOUNT $CUR for the whole billing account: emails at 50% and 90%, the service acts at 100%" \
		gcloud billing budgets create --billing-project="$G" --billing-account="$BA" --display-name="$PREFIX total" \
		--budget-amount="$TAMOUNT$CUR" --calendar-period=month --credit-types-treatment=exclude-all-credits \
		--threshold-rule=percent=0.5 --threshold-rule=percent=0.9 --threshold-rule=percent=1.0 \
		--notifications-rule-pubsub-topic="projects/$G/topics/$TOPIC"
	capture BUDGETS "" "Read the budgets back to check their amounts" \
		gcloud billing budgets list --billing-project="$G" --billing-account="$BA" --filter="displayName~'^$PREFIX'" \
		--format='value(displayName,amount.specifiedAmount.units,amount.specifiedAmount.currencyCode)'
	if [ "$APPLY" = 1 ]; then
		check_line() {
			printf '%s\n' "$BUDGETS" | grep -q "^$PREFIX: $1	$PAMOUNT	$CUR\$" ||
				{ echo "budget for $1 isn't $PAMOUNT $CUR: $BUDGETS" >&2; exit 1; }
		}
		each_project check_line
		printf '%s\n' "$BUDGETS" | grep -q "^$PREFIX total	$TAMOUNT	$CUR\$" ||
			{ echo "the total budget isn't $TAMOUNT $CUR: $BUDGETS" >&2; exit 1; }
		echo "Budgets checked. The service is in dry-run: watch its logs, then run --arm."
	fi
	;;
remove)
	[ "$APPLY" = 1 ] || echo "Plan only: nothing runs. Add --apply to run these commands, in order."
	delete_budgets "$PREFIX"
	step "Delete the usage check" gcloud scheduler jobs delete "$JOB" --location="$R" --project="$G" --quiet
	step "Delete the push subscription" gcloud pubsub subscriptions delete "$SUB" --project="$G" --quiet
	step "Delete the service" gcloud run services delete "$SERVICE" --region="$R" --project="$G" --quiet
	step "Delete the image repository" gcloud artifacts repositories delete "$REPO" --location="$R" --project="$G" --quiet
	step "Delete the dead-letter subscription" gcloud pubsub subscriptions delete "$DLSUB" --project="$G" --quiet
	step "Delete the dead-letter topic" gcloud pubsub topics delete "$DLT" --project="$G" --quiet
	step "Delete the budgets topic" gcloud pubsub topics delete "$TOPIC" --project="$G" --quiet
	step "Take Billing Account Viewer back" \
		gcloud billing accounts remove-iam-policy-binding "$BA" --member="serviceAccount:$SA_RUN" --role=roles/billing.viewer
	[ -z "$PROJECTS" ] || each_project ungrant
	step "Delete the invoker identity" gcloud iam service-accounts delete "$SA_INV" --project="$G" --quiet
	step "Delete the service's identity" gcloud iam service-accounts delete "$SA_RUN" --project="$G" --quiet
	if [ "$CREATE_GUARD" = 1 ]; then
		step "Delete the guard project (recoverable for 30 days)" gcloud projects delete "$G" --quiet
	else
		echo "The guard project $G stays (it existed before). Unlink its billing with: gcloud billing projects unlink $G"
	fi
	;;
arm | disarm)
	km=dry-run
	[ "$MODE" = arm ] && km=armed
	step "Set KILL_MODE=$km: $( [ "$km" = armed ] && echo 'from now on it UNLINKS billing' || echo 'it only logs what it would unlink')" \
		gcloud run services update "$SERVICE" --region="$R" --project="$G" --update-env-vars=KILL_MODE="$km"
	;;
test)
	case ",$PROJECTS," in *",$TARGET,"*) echo "$TARGET is one of the real projects; use a throwaway project" >&2; exit 2 ;; esac
	[ "$APPLY" = 1 ] || echo "Plan only: nothing runs. Add --apply to run these commands, in order."
	echo "Test on a THROWAWAY project: if the service is armed, $TARGET loses billing within hours."
	grant "$TARGET"
	step "Add $TARGET to the projects the service may switch off" \
		gcloud run services update "$SERVICE" --region="$R" --project="$G" --update-env-vars="^@^PROJECTS=$PROJECTS,$TARGET"
	budget "$TARGET" 0.01
	echo "Then watch: gcloud run services logs read $SERVICE --region=$R --project=$G"
	echo "Afterwards: sh killswitch/setup.sh --remove-test $TARGET --apply; re-enable it with gcloud billing projects link $TARGET --billing-account=BILLING_ACCOUNT"
	;;
remove-test)
	[ "$APPLY" = 1 ] || echo "Plan only: nothing runs. Add --apply to run these commands, in order."
	delete_budgets "$PREFIX: $TARGET\$"
	step "Take $TARGET off the service's list" \
		gcloud run services update "$SERVICE" --region="$R" --project="$G" --update-env-vars="^@^PROJECTS=$PROJECTS"
	ungrant "$TARGET"
	;;
esac
