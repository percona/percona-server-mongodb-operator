import groovy.transform.Field

@Field def zone = 'us-central1-a'
@Field def testUrlPrefix = 'https://percona-jenkins-artifactory-public.s3.amazonaws.com/cloud-psmdb-operator'
@Field def tests = []
@Field def reportHtml = 'e2e-test-report.html'
@Field def reportXml = 'e2e-test-report.xml'
@Field int clusterCount = 15
// Tests that run at the same time on each cluster. 1 runs one test at a time per cluster.
@Field int testsPerCluster = 3
// Cluster load with several tests per cluster: `kubectl top nodes` every loadIntervalSeconds. A
// cluster counts as highly loaded when its busiest node stays at loadCpuPercent CPU or
// loadMemoryPercent memory for loadHighAfterSeconds without a break.
@Field int loadIntervalSeconds = 30
@Field int loadCpuPercent = 90
@Field int loadMemoryPercent = 70
@Field int loadHighAfterSeconds = 120
@Field def clusterLoadLines = [:]
// Start guard thresholds, described with ownCluster and locks in e2e-tests/README.md.
@Field int admitCpuPercent = 60
@Field int admitMemoryPercent = 60
@Field int admitAfterStartSeconds = 120
// Per cluster: last test start, the open load wait and the wait totals. Guarded by tests.
@Field def startGuards = [:]

// Targeted e2e tests for PRs:
// - With the "only-targeted-e2e-tests" label, push builds do not run e2e tests.
// - A PR comment "/run arbiter limits" (or "/run tests=arbiter,limits") from a repository
//   collaborator starts a build (issueCommentTrigger) that runs only those tests, also when
//   they already passed on this commit. "/run group=backup" (or "groups=backup,sharding")
//   runs the PR suite tests of those groups from e2e-tests/tests.yaml; names and groups mix.
// - Plain "/run" or "/retest" runs the PR suite without the tests that already passed on
//   this commit, so it reruns only the failed ones (like Build Now).
// - Merge gate: with the label, a push build without a passed e2e run on its commit ends UNSTABLE,
//   so the required Jenkins check is not green until a /run (or /retest) build passes on that commit.
//   A push that changes only .e2eignore files keeps the previous green result.
// - A test that failed on a PR keeps every later e2e build of the PR UNSTABLE until the test passes,
//   also on a later commit, so a /run of other tests cannot hide the failure. Failures of tests that
//   are no longer in the PR suite (renamed or removed) are ignored.
// - A new build stops the running one (abortPrevious), so the trigger matches only well-formed
//   commands; a typo such as "/run Arbiter" starts nothing. Unknown test or group names get a reply.
// - The PR keeps one report comment with the results of earlier builds collapsed (see reportMarker).
@Field String targetedTestsLabel = 'only-targeted-e2e-tests'
@Field def requestedTests = []
@Field def requestedGroups = []
@Field boolean waitingForTargetedRun = false
@Field def failedEarlierOnPR = []
@Field def prSuiteTests = []

boolean isCommentBuild() {
    return env.GITHUB_COMMENT != null
}

boolean isTargetedRun() {
    return requestedTests || requestedGroups
}

// Parses the first line of a "/run" or "/retest" comment into [tests: [...], groups: [...]].
// Both empty means the PR suite without the tests that already passed on this commit.
Map parseRunComment(String comment) {
    def line = comment.trim().split('\n')[0].trim()
    def words = line.split('\\s+')
    def usage = "Use '/run name1 name2', '/run tests=name1,name2' or '/run groups=group1,group2'."
    if (words[0] == '/retest') {
        if (words.size() > 1) {
            error "'/retest' takes no test names. Use '/run name1 name2' to run selected tests."
        }
        return [tests: [], groups: []]
    }
    if (words[0] != '/run') {
        error "The first line must start with '/run' or '/retest'."
    }
    def result = [tests: [], groups: []]
    for (int i = 1; i < words.size(); i++) {
        def word = words[i]
        def kind = 'tests'
        def eq = word.indexOf('=')
        if (eq >= 0) {
            def key = word.substring(0, eq)
            if (['test', 'tests'].contains(key)) {
                kind = 'tests'
            } else if (['group', 'groups'].contains(key)) {
                kind = 'groups'
            } else {
                error "Unknown option '${key}=' in '${line}'. ${usage}"
            }
            word = word.substring(eq + 1)
        }
        for (name in word.split(',')) {
            if (!name) {
                continue
            }
            if (!(name ==~ /[a-z0-9][a-z0-9-]*/)) {
                error "Invalid ${kind == 'groups' ? 'group' : 'test'} name '${name}' in '${line}'. ${usage}"
            }
            if (!result[kind].contains(name)) {
                result[kind].add(name)
            }
        }
    }
    if (!result.tests && !result.groups && words.size() > 1) {
        error "No test or group names in '${line}'."
    }
    return result
}

void readRunComment() {
    if (!isCommentBuild()) {
        return
    }
    echo "Build started by a comment from ${env.GITHUB_COMMENT_AUTHOR}: ${env.GITHUB_COMMENT}"
    try {
        def parsed = parseRunComment(env.GITHUB_COMMENT)
        requestedTests = parsed.tests
        requestedGroups = parsed.groups
    } catch (Exception e) {
        rejectRunComment(e.message)
    }
    if (requestedTests) {
        echo "Requested tests: ${requestedTests.join(', ')}"
    }
    if (requestedGroups) {
        echo "Requested groups: ${requestedGroups.join(', ')}"
    }
    if (!isTargetedRun()) {
        echo "Running the tests that did not pass on this commit yet."
    }
}

// Marks a commit on which a build ran e2e tests and all of them passed. "_" never occurs in test names.
String e2ePassedMarker() {
    return "${env.GIT_BRANCH}-${env.GIT_SHORT_COMMIT}_e2e-passed"
}

// Failure markers are kept per PR, not per commit: a test that failed on any commit of the PR stays
// listed until it passes, so a new push does not forget earlier failures.
String failedTestsPath() {
    return "s3://percona-jenkins-artifactory/${JOB_NAME}/failed-tests/"
}

void markTestFailed(String testName) {
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh """
            touch failed-${testName}
            aws s3 cp --quiet failed-${testName} ${failedTestsPath()}${testName} || :
        """
    }
}

void clearTestFailed(String testName) {
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh "aws s3 rm --quiet ${failedTestsPath()}${testName} || :"
    }
}

// Tests of the current PR suite whose latest run on this PR failed, in this build or an earlier one.
List failedTestsOnPR() {
    def out = ''
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        out = sh(script: "aws s3 ls ${failedTestsPath()} || :", returnStdout: true).trim()
    }
    def failed = []
    for (line in out.split('\n')) {
        def parts = line.trim().tokenize(' ')
        if (parts && prSuiteTests.contains(parts[-1])) {
            failed.add(parts[-1])
        } else if (parts && parts.size() == 4) {
            echo "Ignoring the failure of ${parts[-1]}: it is not in the PR suite anymore."
        }
    }
    return failed
}

boolean e2ePassedOnCommit() {
    def status = 1
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        status = sh(
            script: "aws s3api head-object --bucket percona-jenkins-artifactory --key ${JOB_NAME}/${env.GIT_SHORT_COMMIT}/${e2ePassedMarker()} >/dev/null 2>&1",
            returnStatus: true
        )
    }
    return status == 0
}

// Merge gate for PRs with the targeted label: the push build skips e2e tests, and its result keeps
// the required Jenkins check failed until an e2e run passes on this commit.
void requireTargetedRun() {
    if (e2ePassedOnCommit()) {
        echo "An e2e run already passed on ${env.GIT_SHORT_COMMIT}. Keeping the PR check green."
        return
    }
    waitingForTargetedRun = true
    currentBuild.result = 'UNSTABLE'
    currentBuild.description = "No e2e run on this commit yet: comment /run <test> ..."
    echo "No e2e run passed on ${env.GIT_SHORT_COMMIT} yet. The PR check stays failed until a '/run <test> ...' or '/retest' build passes on this commit."
}

void rejectRunComment(String reason) {
    needToRunTests = false
    pullRequest.comment("@${env.GITHUB_COMMENT_AUTHOR} Your comment did not start the tests: ${reason}${stoppedBuildNote()}")
    error reason
}

// disableConcurrentBuilds(abortPrevious) stops the running build as soon as a comment build is
// queued, before the comment is checked. Tell the author when a rejected comment did that.
String stoppedBuildNote() {
    def prev = currentBuild.previousBuild
    if (prev == null) {
        return ''
    }
    def stoppedByThis = prev.result == null ||
        (prev.result == 'ABORTED' && prev.startTimeInMillis + prev.duration >= currentBuild.timeInMillis - 60000)
    if (!stoppedByThis) {
        return ''
    }
    return " It also stopped build #${prev.number}; comment `/retest` (or repeat its `/run` command) to run those tests again."
}

boolean hasLabel(String label) {
    try {
        return pullRequest.labels.contains(label)
    } catch (Exception e) {
        echo "Could not read PR labels: ${e.message}"
    }
    return false
}

void createCluster(String CLUSTER_SUFFIX) {
    withCredentials([string(credentialsId: 'GCP_PROJECT_ID', variable: 'GCP_PROJECT'), file(credentialsId: 'gcloud-key-file', variable: 'CLIENT_SECRET_FILE')]) {
        sh """
            export GKE_CLUSTER_NAME=${CLUSTER_NAME}-${CLUSTER_SUFFIX}
            export KUBECONFIG=/tmp/\$GKE_CLUSTER_NAME
            export CLOUDSDK_CONFIG=/tmp/gcloud-\$GKE_CLUSTER_NAME
            gcloud auth activate-service-account --key-file "\$CLIENT_SECRET_FILE"
            gcloud config set project "\$GCP_PROJECT"
            GKE_VERSION=\$(gcloud container get-server-config --zone ${zone} --flatten='channels[].validVersions[]' --filter='channels.channel=STABLE' --format='value(channels.validVersions)' | sort -V | head -n1)
            if [ -z "\${GKE_VERSION}" ]; then
                echo "Failed to detect the minimum Kubernetes version from the GKE stable release channel"
                exit 1
            fi

            cluster_exists() {
                gcloud container clusters describe "\${GKE_CLUSTER_NAME}" --zone ${zone} >/dev/null 2>&1
            }

            delete_cluster() {
                for attempt in 1 2; do
                    if gcloud container clusters delete "\${GKE_CLUSTER_NAME}" --zone ${zone} --quiet; then
                        return 0
                    fi
                    if ! cluster_exists; then
                        return 0
                    fi
                    if [ \${attempt} -eq 1 ]; then
                        echo "Failed to delete GKE cluster \${GKE_CLUSTER_NAME}; retrying in 10 seconds"
                        sleep 10
                    fi
                done
                return 1
            }

            ret_num=0
            while [ \${ret_num} -lt 15 ]; do
                ret_val=0
                if cluster_exists; then
                    delete_cluster || echo "Unable to remove existing GKE cluster \${GKE_CLUSTER_NAME}; continuing with cluster creation"
                fi
                echo "Creating GKE cluster \${GKE_CLUSTER_NAME} with Kubernetes version \${GKE_VERSION} from the stable release channel"
                gcloud container clusters create "\${GKE_CLUSTER_NAME}" \
                    --zone=${zone} \
                    --machine-type='n1-standard-4' \
                    --cluster-version="\${GKE_VERSION}" \
                    --num-nodes=3 \
                    --labels='delete-cluster-after-hours=6' \
                    --disk-size=30 \
                    --network=jenkins-vpc \
                    --subnetwork=jenkins-${CLUSTER_SUFFIX} \
                    --cluster-ipv4-cidr=/21 \
                    --enable-ip-alias \
                    --no-enable-autoupgrade \
                    --monitoring=NONE \
                    --logging=NONE \
                    --no-enable-managed-prometheus \
                    --workload-pool=\$GCP_PROJECT.svc.id.goog \
                    --quiet && \
                kubectl create clusterrolebinding cluster-admin-binding --clusterrole cluster-admin --user jenkins@"\$GCP_PROJECT".iam.gserviceaccount.com || ret_val=\$?
                if [ \${ret_val} -eq 0 ]; then break; fi
                ret_num=\$((ret_num + 1))
            done
            if [ \${ret_num} -eq 15 ]; then
                if cluster_exists; then
                    delete_cluster || true
                fi
                exit 1
            fi
        """
   }
}

void shutdownCluster(String CLUSTER_SUFFIX) {
    withCredentials([string(credentialsId: 'GCP_PROJECT_ID', variable: 'GCP_PROJECT'), file(credentialsId: 'gcloud-key-file', variable: 'CLIENT_SECRET_FILE')]) {
        sh """
            export GKE_CLUSTER_NAME=${CLUSTER_NAME}-${CLUSTER_SUFFIX}
            export KUBECONFIG=/tmp/\$GKE_CLUSTER_NAME
            export CLOUDSDK_CONFIG=/tmp/gcloud-\$GKE_CLUSTER_NAME
            gcloud auth activate-service-account --key-file "\$CLIENT_SECRET_FILE"
            gcloud config set project "\$GCP_PROJECT"
            for namespace in \$(kubectl get namespaces --no-headers | awk '{print \$1}' | grep -vE "^kube-|^openshift" | sed '/-operator/ s/^/1-/' | sort | sed 's/^1-//'); do
                kubectl delete deployments --all -n \$namespace --force --grace-period=0 || true
                kubectl delete sts --all -n \$namespace --force --grace-period=0 || true
                kubectl delete replicasets --all -n \$namespace --force --grace-period=0 || true
                kubectl delete poddisruptionbudget --all -n \$namespace --force --grace-period=0 || true
                kubectl delete services --all -n \$namespace --force --grace-period=0 || true
                kubectl delete pods --all -n \$namespace --force --grace-period=0 || true
            done
            kubectl get svc --all-namespaces || true
            gcloud container clusters delete --zone ${zone} "\$GKE_CLUSTER_NAME"
        """
   }
}

void deleteOldClusters(String FILTER) {
    withCredentials([string(credentialsId: 'GCP_PROJECT_ID', variable: 'GCP_PROJECT'), file(credentialsId: 'gcloud-key-file', variable: 'CLIENT_SECRET_FILE')]) {
        sh """
            if gcloud --version > /dev/null 2>&1; then
                gcloud auth activate-service-account --key-file "\$CLIENT_SECRET_FILE"
                gcloud config set project "\$GCP_PROJECT"
                for GKE_CLUSTER in \$(gcloud container clusters list --format='csv[no-heading](name)' --filter="$FILTER"); do
                    GKE_CLUSTER_STATUS=\$(gcloud container clusters list --format='csv[no-heading](status)' --filter="name=\$GKE_CLUSTER")
                    retry=0
                    while [ "\$GKE_CLUSTER_STATUS" == "PROVISIONING" ]; do
                        echo "Cluster \$GKE_CLUSTER is being provisioned, waiting before delete."
                        sleep 10
                        GKE_CLUSTER_STATUS=\$(gcloud container clusters list --format='csv[no-heading](status)' --filter="name=\$GKE_CLUSTER")
                        let retry+=1
                        if [ \$retry -ge 60 ]; then
                            echo "Cluster \$GKE_CLUSTER to delete is being provisioned for too long. Skipping..."
                            break
                        fi
                    done
                    gcloud container clusters delete --async --zone ${zone} --quiet \$GKE_CLUSTER || true
                done
            fi
        """
   }
}

void pushLogFile(String FILE_NAME) {
    def LOG_FILE_PATH="e2e-tests/logs/${FILE_NAME}.log"
    def LOG_FILE_NAME="${FILE_NAME}.log"
    echo "Push logfile $LOG_FILE_NAME file to S3!"
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh label: "Push ${LOG_FILE_NAME} to S3", script: """
            S3_PATH=s3://percona-jenkins-artifactory-public/\$JOB_NAME/${env.GIT_SHORT_COMMIT}
            if [ ! -f ${LOG_FILE_PATH} ]; then
                mkdir -p e2e-tests/logs
                cat > ${LOG_FILE_PATH} <<EOF
Log file ${LOG_FILE_NAME} was not found in Jenkins workspace.
The test may have timed out or terminated before the test runner created/flushed the log.
Build URL: ${BUILD_URL}
EOF
            fi
            aws s3 ls \$S3_PATH/${LOG_FILE_NAME} || :
            aws s3 cp --content-type text/plain --quiet ${LOG_FILE_PATH} \$S3_PATH/${LOG_FILE_NAME}
        """
    }
}

// Publishes the Allure report of the tests run in this build. It is kept with the build in
// Jenkins (not uploaded to S3) and removed by the build retention. A publishing problem
// does not fail the build. Returns true when the report was published.
boolean publishAllureReport() {
    if (sh(returnStatus: true, script: 'ls e2e-tests/allure-results/*-result.json >/dev/null 2>&1') != 0) {
        echo 'No Allure results in e2e-tests/allure-results, skipping the Allure report'
        return false
    }
    try {
        allure includeProperties: false, results: [[path: 'e2e-tests/allure-results']]
        return true
    } catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        throw exc
    } catch (Throwable exc) {
        // Throwable: a missing plugin raises NoSuchMethodError, which is not an Exception.
        echo "Warning: failed to publish the Allure report: ${exc}"
        return false
    }
}

// The Allure timeline groups tests by their host and thread labels. All slots run on one Jenkins
// agent, so pytest gives every test the same host. This sets host to the cluster and thread to the
// slot, adds a "Cluster" parameter and the cluster load while each test case ran, attaches the
// cleanup log to the test case that finished last, and moves the results into
// e2e-tests/allure-results. loadWaitSeconds: how long the slot waited for the cluster load before
// it started the test. A problem here does not fail the build.
void finishSlotAllureResults(String resultsDir, String cluster, String slot, String cleanupLog, Integer loadWaitSeconds) {
    try {
        withEnv([
            "RESULTS=${resultsDir}",
            "LABEL_HOST=${CLUSTER_NAME}-${cluster}",
            "LABEL_THREAD=${slot}",
            "LOAD_WAIT=${loadWaitSeconds > 0 ? formatDuration(loadWaitSeconds) : ''}",
            "CLEANUP_LOG=${cleanupLog}",
            "LOAD_SAMPLES=${clusterLoadSamples(cluster)}",
            "CPU_LIMIT=${loadCpuPercent}",
            "MEM_LIMIT=${loadMemoryPercent}",
            "INTERVAL=${loadIntervalSeconds}"
        ]) {
            sh label: "Label the Allure results in ${resultsDir}", script: '''
                [ -d "$RESULTS" ] || exit 0
                for result in "$RESULTS"/*-result.json; do
                    [ -f "$result" ] || continue
                    # excluded parameters: the values differ between attempts, and Allure groups a retry
                    # with its earlier attempts only when their parameters match.
                    jq --arg host "$LABEL_HOST" --arg thread "$LABEL_THREAD" --arg wait "$LOAD_WAIT" '
                        .labels = ([(.labels // [])[] | select(.name != "host" and .name != "thread")]
                            + [{"name": "host", "value": $host}, {"name": "thread", "value": $thread}])
                        | .parameters = ((.parameters // [])
                            + [{"name": "Cluster", "value": ($host + " (" + $thread + ")"), "excluded": true}]
                            + (if $wait == "" then [] else [{"name": "Waited for cluster load", "value": $wait, "excluded": true}] end))
                    ' "$result" > "$result.tmp" && mv "$result.tmp" "$result"

                    [ -s "$LOAD_SAMPLES" ] || continue
                    # The window starts one interval before the test case, so a short case still gets a sample.
                    start=$(jq -r '((.start // 0) / 1000 | floor)' "$result")
                    stop=$(jq -r '((.stop // 0) / 1000 | ceil)' "$result")
                    from=$((start - INTERVAL))
                    summary=$(awk -v cpu_limit="$CPU_LIMIT" -v mem_limit="$MEM_LIMIT" -v interval="$INTERVAL" \
                        -v from="$from" -v to="$stop" -f "$LOAD_SAMPLES.awk" "$LOAD_SAMPLES")
                    get() { printf '%s\\n' "$summary" | sed -n "s/^$1=//p"; }
                    [ "$(get samples)" != 0 ] || continue

                    value="busiest node CPU $(get cpu_peak)%, memory $(get mem_peak)%"
                    [ "$(get cpu_over)" = 0 ] || value="$value; CPU ${CPU_LIMIT}%+ for $(get cpu_over)s"
                    [ "$(get mem_over)" = 0 ] || value="$value; memory ${MEM_LIMIT}%+ for $(get mem_over)s"

                    attachment="$(basename "$result" -result.json)-cluster-load-attachment.txt"
                    {
                        echo "Cluster load while the test case ran ($value)."
                        echo "Samples every ${INTERVAL}s from kubectl top nodes, seconds from the test case start."
                        echo
                        echo "second node cpu cpu% memory memory%"
                        awk -v from="$from" -v to="$stop" -v start="$start" \
                            '$1 >= from && $1 <= to { $1 = $1 - start; print }' "$LOAD_SAMPLES"
                    } > "$RESULTS/$attachment"

                    jq --arg value "$value" --arg source "$attachment" '
                        .parameters = ((.parameters // []) + [{"name": "Cluster load", "value": $value, "excluded": true}])
                        | .attachments = ((.attachments // []) + [{"name": "Cluster load", "source": $source, "type": "text/plain"}])
                    ' "$result" > "$result.tmp" && mv "$result.tmp" "$result"
                done

                # The cleanup runs once after the whole test, so its log goes to the last test case.
                last=$(for result in "$RESULTS"/*-result.json; do
                    [ -f "$result" ] && printf '%s %s\\n' "$(jq -r '.stop // 0' "$result")" "$result"
                done | sort -n | tail -1 | cut -d' ' -f2-)
                if [ -n "$last" ] && [ -s "$CLEANUP_LOG" ]; then
                    attachment="$(basename "$last" -result.json)-cleanup-attachment.txt"
                    cp "$CLEANUP_LOG" "$RESULTS/$attachment"
                    jq --arg source "$attachment" '
                        .attachments = ((.attachments // []) + [{"name": "Cleanup after the test", "source": $source, "type": "text/plain"}])
                    ' "$last" > "$last.tmp" && mv "$last.tmp" "$last"
                fi
                mkdir -p e2e-tests/allure-results
                find "$RESULTS" -mindepth 1 -maxdepth 1 -exec mv -f {} e2e-tests/allure-results/ \\;
                rm -rf "$RESULTS"
            '''
        }
    } catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        throw exc
    } catch (allureErr) {
        echo "Warning: failed to label the Allure results in ${resultsDir}: ${allureErr}"
    }
}

String clusterLoadSamples(String cluster) {
    return "${env.WORKSPACE}/cluster-load-${CLUSTER_NAME}-${cluster}.samples"
}

// Samples the cluster every loadIntervalSeconds in a background loop on the agent
// (clusterLoadSampler). The loop stops when finishClusterLoad deletes the pid file or the
// workspace is deleted. GKE has metrics-server by default; without it the samples file stays empty.
void startClusterLoad(String cluster) {
    def samples = clusterLoadSamples(cluster)
    try {
        // Written once here: the slots of the cluster read them at the same time.
        writeFile file: "${samples}.awk", text: clusterLoadAwk()
        writeFile file: "${samples}.busy.awk", text: clusterBusyAwk()
        writeFile file: "${samples}.sh", text: clusterLoadSampler()
        withEnv([
            "KUBECONFIG=/tmp/${CLUSTER_NAME}-${cluster}",
            "LOAD_SAMPLES=${samples}",
            "LOAD_INTERVAL=${loadIntervalSeconds}",
            "ADMIT_CPU=${admitCpuPercent}",
            "ADMIT_MEMORY=${admitMemoryPercent}"
        ]) {
            // JENKINS_NODE_COOKIE and BUILD_ID keep Jenkins from killing the loop when this step ends.
            sh label: "Start the cluster load sampler on ${CLUSTER_NAME}-${cluster}", script: '''
                rm -f "$LOAD_SAMPLES" "$LOAD_SAMPLES.pid" "$LOAD_SAMPLES.unschedulable" "$LOAD_SAMPLES.busy"
                touch "$LOAD_SAMPLES" "$LOAD_SAMPLES.unschedulable"
                JENKINS_NODE_COOKIE=dontKillMe BUILD_ID=dontKillMe nohup bash "$LOAD_SAMPLES.sh" </dev/null >/dev/null 2>&1 &
                echo $! > "$LOAD_SAMPLES.pid"
            '''
        }
    } catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        throw exc
    } catch (loadErr) {
        echo "Warning: cluster load sampling did not start on ${CLUSTER_NAME}-${cluster}: ${loadErr}"
    }
}

// Stops sampling and prints one line with the cluster's load, which writeClusterLoadEnvironment
// also adds to the Allure overview. Never fails the build.
void finishClusterLoad(String cluster) {
    def samples = clusterLoadSamples(cluster)
    try {
        def output = sh(label: "Stop the cluster load sampler on ${CLUSTER_NAME}-${cluster}", returnStdout: true, script: """
            if [ -f '${samples}.pid' ]; then
                kill "\$(cat '${samples}.pid')" 2>/dev/null || true
                rm -f '${samples}.pid'
            fi
            if [ ! -s '${samples}' ]; then echo samples=0; exit 0; fi
            awk -v cpu_limit=${loadCpuPercent} -v mem_limit=${loadMemoryPercent} \
                -v interval=${loadIntervalSeconds} -v from=0 -v to=0 \
                -f '${samples}.awk' '${samples}'
        """).trim()
        def s = [samples: '0']
        for (line in output.split('\n')) {
            def parts = line.split('=', 2)
            if (parts.size() == 2) {
                s[parts[0]] = parts[1]
            }
        }
        def waits = finishStartGuard(cluster)
        def waitsText = "start waits: ${waits.count}" + (waits.count > 0 ? ", ${formatDuration(waits.seconds)} total" : '')
        if (s.samples == '0') {
            echo "Cluster load on ${CLUSTER_NAME}-${cluster}: no samples (is metrics-server running?), ${waitsText}"
            return
        }
        def high = (s.cpu_longest as Integer) >= loadHighAfterSeconds || (s.mem_longest as Integer) >= loadHighAfterSeconds
        def summary = "${high ? 'HIGH ' : ''}busiest node CPU peak ${s.cpu_peak}% " +
            "(${s.cpu_over}s at ${loadCpuPercent}%+), memory peak ${s.mem_peak}% " +
            "(${s.mem_over}s at ${loadMemoryPercent}%+), cluster average CPU peak ${s.cluster_cpu_peak}%, ${waitsText}"
        echo "Cluster load on ${CLUSTER_NAME}-${cluster}: ${summary}"
        recordClusterLoad(cluster, summary)
    } catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        throw exc
    } catch (loadErr) {
        echo "Warning: cluster load report failed on ${CLUSTER_NAME}-${cluster}: ${loadErr}"
    }
}

@NonCPS
void recordClusterLoad(String cluster, String summary) {
    synchronized (clusterLoadLines) {
        clusterLoadLines[cluster] = summary
    }
}

// One Environment entry per cluster on the Allure overview. Tests write environment.properties
// into their results, so this runs after they all finished.
void writeClusterLoadEnvironment() {
    if (!clusterLoadLines || !fileExists('e2e-tests/allure-results')) {
        return
    }
    def lines = ["Tests.per.cluster=${testsPerCluster}"]
    for (cluster in clusterLoadLines.keySet().sort()) {
        lines << "Cluster.load.${cluster}=${clusterLoadLines[cluster]}"
    }
    def file = 'e2e-tests/allure-results/environment.properties'
    def existing = fileExists(file) ? readFile(file).trim() : ''
    writeFile file: file, text: (existing ? existing + '\n' : '') + lines.join('\n') + '\n'
}

// Reduces the samples to one line per timestamp (the busiest node) and prints key=value lines.
// Time above a limit counts whole sample intervals; *_longest is the longest unbroken stretch.
String clusterLoadAwk() {
    return '''
BEGIN { cpu_peak = -1; mem_peak = -1; cluster_peak = -1 }
function flush() {
    if (ts == "") return
    n++
    if (maxc >= cpu_limit) { cpu_over += interval; cpu_run += interval } else cpu_run = 0
    if (cpu_run > cpu_longest) cpu_longest = cpu_run
    if (maxm >= mem_limit) { mem_over += interval; mem_run += interval } else mem_run = 0
    if (mem_run > mem_longest) mem_longest = mem_run
    mean = sumc / cnt
    mean_total += mean
    if (mean > cluster_peak) cluster_peak = mean
    if (maxc > cpu_peak) { cpu_peak = maxc; cpu_node = maxcn; cpu_at = ts }
    if (maxm > mem_peak) { mem_peak = maxm; mem_node = maxmn; mem_at = ts }
}
$4 ~ /%$/ && $6 ~ /%$/ && $1 >= from && (to == 0 || $1 <= to) {
    if ($1 != ts) { flush(); ts = $1; maxc = -1; maxm = -1; sumc = 0; cnt = 0 }
    c = $4 + 0
    m = $6 + 0
    if (c > maxc) { maxc = c; maxcn = $2 }
    if (m > maxm) { maxm = m; maxmn = $2 }
    sumc += c
    cnt++
}
END {
    flush()
    if (n == 0) { print "samples=0"; exit }
    printf "samples=%d\\n", n
    printf "cpu_peak=%d\\ncpu_node=%s\\ncpu_at=%s\\n", cpu_peak, cpu_node, cpu_at
    printf "cpu_over=%d\\ncpu_longest=%d\\n", cpu_over, cpu_longest
    printf "mem_peak=%d\\nmem_node=%s\\nmem_at=%s\\n", mem_peak, mem_node, mem_at
    printf "mem_over=%d\\nmem_longest=%d\\n", mem_over, mem_longest
    printf "cluster_cpu_peak=%d\\ncluster_cpu_mean=%d\\n", cluster_peak, mean_total / n
}
'''
}

// The background loop of startClusterLoad. Each sample appends `kubectl top nodes` to the samples
// file (<epoch> <node> <cpu cores> <cpu%> <memory> <memory%>) and the Pending pods the scheduler
// cannot place for lack of CPU, memory or pod slots to <samples>.unschedulable (<epoch> <count>
// [<namespace>/<name> of the first]); a pod that can never be placed (affinity, PVC) does not count.
// Then it writes the start guard state to <samples>.busy (<epoch> <clusterBusyAwk output>), which
// the slots read.
String clusterLoadSampler() {
    return '''
set -o pipefail
unschedulable='[.items[] | select([.status.conditions[]? | select(.type == "PodScheduled" and .reason == "Unschedulable"
    and (.message // "" | test("Insufficient (cpu|memory)|Too many pods")))] | length > 0)]
    | "\\(length)" + (if length > 0 then " \\(.[0].metadata.namespace)/\\(.[0].metadata.name)" else "" end)'
while [ -e "$LOAD_SAMPLES" ]; do
    now=$(date +%s)
    kubectl top nodes --no-headers --request-timeout=20s 2>/dev/null | sed "s/^/$now /" >> "$LOAD_SAMPLES"
    if pods=$(kubectl get pods --all-namespaces --field-selector=status.phase=Pending -o json --request-timeout=20s 2>/dev/null \\
        | jq -r "$unschedulable"); then
        echo "$now $pods" >> "$LOAD_SAMPLES.unschedulable"
    fi
    state=$(awk -v now="$(date +%s)" -v interval="$LOAD_INTERVAL" -v cpu_limit="$ADMIT_CPU" -v mem_limit="$ADMIT_MEMORY" \\
        -f "$LOAD_SAMPLES.busy.awk" "$LOAD_SAMPLES" "$LOAD_SAMPLES.unschedulable")
    echo "$(date +%s) $state" > "$LOAD_SAMPLES.busy.tmp" && mv "$LOAD_SAMPLES.busy.tmp" "$LOAD_SAMPLES.busy"
    sleep "$LOAD_INTERVAL"
done
'''
}

// Prints why a new test must wait, "free", or "unknown" when there was never a node sample.
// - Busy needs two samples in a row: one can catch a short spike or a pod still being placed.
// - Under load kubectl times out, so node samples that stopped coming count as busy, and
//   Unschedulable pods count until a pod query shows none.
// - Fewer nodes with samples than the most seen so far means a lost node (GKE preemptible nodes).
// - The 40s slack covers two kubectl timeouts in one sample cycle.
String clusterBusyAwk() {
    return '''
NF == 6 && $4 ~ /%$/ && $6 ~ /%$/ {
    if ($1 != ts) { prev_ts = ts; prev_cpu = cpu; prev_mem = mem; prev_nodes = nodes; ts = $1; cpu = -1; mem = -1; nodes = 0 }
    if (++nodes > max_nodes) max_nodes = nodes
    c = $4 + 0
    m = $6 + 0
    if (c > cpu) cpu = c
    if (m > mem) mem = m
}
(NF == 2 || NF == 3) && $2 ~ /^[0-9]+$/ {
    prev_pods = pods; pods = $2 + 0; pod = $3
}
END {
    gap = 2 * interval + 40
    if (pods > 0 && prev_pods > 0) {
        printf "unschedulable pods: %d (%s)\\n", pods, pod
    } else if (ts == "") {
        print "unknown"
    } else if (now - ts > gap) {
        printf "no node load sample for %ds\\n", now - ts
    } else if (prev_ts != "" && nodes < max_nodes && prev_nodes < max_nodes) {
        printf "nodes with load samples: %d of %d\\n", nodes, max_nodes
    } else if (prev_ts != "" && ts - prev_ts <= gap \\
        && (cpu >= cpu_limit || mem >= mem_limit) && (prev_cpu >= cpu_limit || prev_mem >= mem_limit)) {
        printf "busiest node CPU %d%%, memory %d%%\\n", cpu, mem
    } else {
        print "free"
    }
}
'''
}

// Why a slot must not start a test next to the running ones, or null when the cluster has room.
// Without node samples (no metrics-server) the guard checks only Unschedulable pods. Without a
// recent state from the sampler (it stopped or never started) the cluster is busy.
// known: the state line a wait step already read (waitForSlotChange), to skip another Read file step.
String clusterBusyReason(String cluster, String known = null) {
    def state = known ?: ''
    try {
        if (!known) {
            state = readFile("${clusterLoadSamples(cluster)}.busy").trim()
        }
    } catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        throw exc
    } catch (ignored) {
        // No state yet.
    }
    def parts = state.split(' ', 2)
    def recent = parts.size() == 2 && parts[0] ==~ /\d+/ &&
        (parts[0] as Long) * 1000L >= new Date().getTime() - 1000L * (3 * loadIntervalSeconds + 40)
    if (!recent) {
        return 'no recent state from the load sampler'
    }
    def reason = parts[1]
    def unknown = reason == 'unknown'
    // An Unschedulable reason says nothing about the node samples: keep the last known/unknown.
    if (!reason.startsWith('unschedulable') && startGuardUnknownChanged(cluster, unknown)) {
        echo unknown ?
            "${CLUSTER_NAME}-${cluster}: no node load samples (no metrics-server?), starting tests without the node load check" :
            "${CLUSTER_NAME}-${cluster}: node load samples are back"
    }
    return (unknown || reason == 'free') ? null : reason
}

// The start guard state of a cluster. The caller holds the tests lock.
@NonCPS
Map startGuard(String cluster) {
    def guard = startGuards[cluster]
    if (guard == null) {
        guard = [lastStart: 0L, waitingSince: null, waits: 0, waitedMillis: 0L, note: null, unknown: false]
        startGuards[cluster] = guard
    }
    return guard
}

// True when a slot must read the cluster load before it claims: tests run on the cluster and the
// last start is admitAfterStartSeconds ago. Before that claimNextTest returns -3.
@NonCPS
Boolean loadCheckDue(String cluster) {
    synchronized (tests) {
        def since = new Date().getTime() - startGuard(cluster).lastStart
        return since >= admitAfterStartSeconds * 1000L && tests.any { it.running && it.cluster == cluster }
    }
}

// The line claimNextTest left for the log when the cluster started or stopped waiting, or null.
@NonCPS
String takeStartGuardNote(String cluster) {
    synchronized (tests) {
        def guard = startGuard(cluster)
        def note = guard.note
        guard.note = null
        return note
    }
}

// True when the state changed between known and unknown (clusterBusyReason). Starts as known, so a
// cluster whose samples work never logs this.
@NonCPS
Boolean startGuardUnknownChanged(String cluster, Boolean unknown) {
    synchronized (tests) {
        def guard = startGuard(cluster)
        def changed = guard.unknown != unknown
        guard.unknown = unknown
        return changed
    }
}

// Seconds until the next start next to running tests is allowed on the cluster, at least 0.
@NonCPS
Integer rampUpLeftSeconds(String cluster) {
    synchronized (tests) {
        def left = admitAfterStartSeconds * 1000L - (new Date().getTime() - startGuard(cluster).lastStart)
        return left > 0 ? ((left / 1000L) as Integer) + 1 : 0
    }
}

// Closes a wait still open when the tests ran out and returns the cluster's load waits.
@NonCPS
Map finishStartGuard(String cluster) {
    synchronized (tests) {
        def guard = startGuard(cluster)
        if (guard.waitingSince != null) {
            guard.waitedMillis += new Date().getTime() - guard.waitingSince
            guard.waitingSince = null
        }
        return [count: guard.waits, seconds: (guard.waitedMillis / 1000L) as Integer]
    }
}

String formatDuration(def seconds) {
    def total = (seconds ?: 0) as Integer
    def rest = total % 60
    def minutes = ((total - rest) / 60) as Integer
    return minutes > 0 ? (rest > 0 ? "${minutes}m${rest}s" : "${minutes}m") : "${rest}s"
}

void pushReportFile() {
    echo "Push ${reportHtml} to S3!"
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh """
            S3_PATH=s3://percona-jenkins-artifactory-public/\$JOB_NAME/${env.GIT_SHORT_COMMIT}
            aws s3 cp --content-type text/html --quiet ${reportHtml} \$S3_PATH/${reportHtml} || :
        """
    }
}

void pushArtifactFile(String FILE_NAME) {
    echo "Push $FILE_NAME file to S3!"

    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh label: "Push the result marker ${FILE_NAME} to S3", script: """
            touch ${FILE_NAME}
            S3_PATH=s3://percona-jenkins-artifactory/\$JOB_NAME/${env.GIT_SHORT_COMMIT}
            aws s3 ls \$S3_PATH/${FILE_NAME} || :
            aws s3 cp --quiet ${FILE_NAME} \$S3_PATH/${FILE_NAME} || :
        """
    }
}

String detectMongoVersion() {
    return sh(
        script: '''
            set -eu
            mongo_image=${IMAGE_MONGOD:-}
            if [ -z "$mongo_image" ]; then
                mongo_image=$(sed -nE 's#.*"IMAGE_MONGOD": "([^"]+)".*#\\1#p' e2e-tests/conftest.py | head -n1)
                if [ -z "$mongo_image" ]; then
                    echo "IMAGE_MONGOD default not found in e2e-tests/conftest.py" >&2
                    exit 1
                fi
            fi

            mongo_version=$(printf '%s\n' "$mongo_image" | sed -nE 's#.*(:main-mongod|:)([0-9]+[.][0-9]+)([.-].*)?$#\\2#p')
            if [ -z "$mongo_version" ]; then
                echo "Unable to detect MongoDB version from image: $mongo_image" >&2
                exit 1
            fi

            printf '%s' "$mongo_version"
        ''',
        returnStdout: true
    ).trim()
}

void initTests() {
    echo "Populating tests into the tests array!"
    def mongoVersion = detectMongoVersion()
    echo "Detected MongoDB version: ${mongoVersion}"

    def selectTests = { String extraArgs ->
        def output = sh(
            script: "export PATH=\"\$HOME/.local/bin:\$PATH\"; uv run e2e-tests/select_tests.py list --suite pr --platform gke --operator-mode cluster-wide --mongo-version ${mongoVersion} ${extraArgs} --format lines",
            returnStdout: true
        ).trim()
        return output.split('\n').findAll { it }
    }
    def records = selectTests('')
    prSuiteTests = records

    if (isTargetedRun()) {
        def suite = "the PR suite for GKE, cluster-wide, MongoDB ${mongoVersion}"
        def unknown = requestedTests.findAll { !records.contains(it) }
        if (unknown) {
            rejectRunComment("not in ${suite}: ${unknown.join(', ')}")
        }
        def selected = [] + requestedTests
        def emptyGroups = []
        for (group in requestedGroups) {
            def groupTests = selectTests("--group ${group}")
            if (!groupTests) {
                emptyGroups.add(group)
            }
            selected.addAll(groupTests)
        }
        if (emptyGroups) {
            rejectRunComment("no tests of group(s) ${emptyGroups.join(', ')} in ${suite}. Groups are listed in e2e-tests/tests.yaml.")
        }
        records = records.findAll { selected.contains(it) }
        echo "Running ${records.size()} selected test(s): ${records.join(', ')}"
    }

    for (int i=0; i<records.size(); i++) {
        tests.add(["name": records[i], "cluster": "NA", "result": "skipped", "time": "0"])
    }

    if (testsPerCluster > 1) {
        loadTestPlacement()
    }

    // This run decides again whether e2e tests passed on this commit (merge gate).
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh "aws s3 rm --quiet s3://percona-jenkins-artifactory/${JOB_NAME}/${env.GIT_SHORT_COMMIT}/${e2ePassedMarker()} || :"
    }

    // A /run comment with names or groups reruns those tests even when they passed on this commit.
    // Their old pass markers are removed first, so a failure here is not hidden by a later /retest.
    if (isTargetedRun()) {
        clearPassMarkers()
    } else {
        markPassedTests()
    }
}

void clearPassMarkers() {
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        for (int i=0; i<tests.size(); i++) {
            def file = "${env.GIT_BRANCH}-${env.GIT_SHORT_COMMIT}-${tests[i]["name"]}"
            sh "aws s3 rm --quiet s3://percona-jenkins-artifactory/${JOB_NAME}/${env.GIT_SHORT_COMMIT}/${file} || :"
        }
    }
    echo "Removed the pass markers of the ${tests.size()} selected test(s) on this commit"
}

// The number of clusters to create: enough for the tests left to run, at most clusterCount, so a
// rebuild or a run of a few tests does not create clusters that get no test.
// - One test per cluster at a time: one cluster per test.
// - Several tests per cluster: one cluster per ownCluster test, plus one per testsPerCluster other
//   tests, and at least as many as the tests that hold the same lock (they cannot share a cluster).
@NonCPS
int neededClusterCount() {
    def own = 0
    def shared = 0
    def lockCounts = [:]
    for (test in tests) {
        if (test.result != 'skipped') {
            continue
        }
        if (testsPerCluster > 1 && test.ownCluster) {
            own++
            continue
        }
        shared++
        for (lock in (test.locks ?: [])) {
            lockCounts[lock] = (lockCounts[lock] ?: 0) + 1
        }
    }
    def perCluster = testsPerCluster > 1 ? testsPerCluster : 1
    def sharedClusters = (shared + perCluster - 1).intdiv(perCluster)
    for (count in lockCounts.values()) {
        sharedClusters = Math.max(sharedClusters, count)
    }
    return Math.min(clusterCount, own + sharedClusters)
}

// Reads the placement tags from e2e-tests/tests.yaml: an ownCluster test runs alone on a cluster,
// and tests with the same lock never run at the same time on one cluster.
void loadTestPlacement() {
    // One line per tagged test: "<name> <own|shared> <lock,lock|->". No pipe after select_tests.py,
    // so its failure fails this step instead of leaving every test shared.
    def output = sh(
        script: '''
            export PATH="$HOME/.local/bin:$PATH"
            out=$(mktemp)
            trap 'rm -f "$out"' EXIT
            uv run e2e-tests/select_tests.py placement > "$out"
            tail -n 1 "$out" \
                | jq -r 'to_entries[] | [.key, (if .value.ownCluster then "own" else "shared" end), ((.value.locks // []) | if length == 0 then "-" else join(",") end)] | join(" ")'
        ''',
        returnStdout: true
    ).trim()
    if (!output) {
        error("select_tests.py placement returned no tagged tests")
    }

    def placement = [:]
    for (line in output.split('\n')) {
        def fields = line.trim().split(' ')
        if (fields.size() != 3 || !(fields[1] in ['own', 'shared'])) {
            error("Unexpected line in the output of select_tests.py placement: '${line}'")
        }
        placement[fields[0]] = [own: fields[1] == 'own', locks: fields[2] == '-' ? [] : fields[2].split(',').toList()]
    }
    def own = 0
    def locked = 0
    for (test in tests) {
        def entry = placement[test.name]
        test.ownCluster = entry ? entry.own : false
        test.locks = entry ? entry.locks : []
        own += test.ownCluster ? 1 : 0
        locked += test.locks ? 1 : 0
    }
    echo "Placement: ${own} tests run alone on a cluster, ${locked} tests have locks"
}

void markPassedTests() {
    echo "Marking passed tests in the tests map!"

    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        sh """
            aws s3 ls "s3://percona-jenkins-artifactory/${JOB_NAME}/${env.GIT_SHORT_COMMIT}/" || :
        """

        def marked = 0
        for (int i=0; i<tests.size(); i++) {
            def testName = tests[i]["name"]
            def file="${env.GIT_BRANCH}-${env.GIT_SHORT_COMMIT}-$testName"
            def retFileExists = sh(
                script: "aws s3api head-object --bucket percona-jenkins-artifactory --key ${JOB_NAME}/${env.GIT_SHORT_COMMIT}/${file} >/dev/null 2>&1",
                returnStatus: true
            )

            if (retFileExists == 0) {
                tests[i]["result"] = "passed"
                marked++
            }
        }
        echo "Marked ${marked}/${tests.size()} test(s) as already passed (will skip on this run)"
    }
}


String formatTime(def time) {
    if (!time || time == "N/A") return "N/A"

    try {
        def totalSeconds = time as Double
        def hours = (totalSeconds / 3600) as Integer
        def minutes = ((totalSeconds % 3600) / 60) as Integer
        def seconds = (totalSeconds % 60) as Integer

        return String.format("%02d:%02d:%02d", hours, minutes, seconds)

    } catch (Exception e) {
        println("Error converting time: ${e.message}")
        return time.toString()
    }
}

@Field def TestsReport = ''
// One line about this build for the "Earlier runs" list of the next report.
@Field def RunSummary = ''

// The PR keeps one e2e report comment. Each build replaces it and carries over the earlier
// runs: the replaced comment's own run line (in runLineMarker) goes on top of its history
// (between historyStart and historyEnd). Only the last maxHistoryRuns runs are kept.
@Field def reportMarker = '<!-- psmdb-e2e-report -->'
@Field def runLineMarker = '<!-- psmdb-e2e-run: '
@Field def historyStart = '<!-- psmdb-e2e-history -->'
@Field def historyEnd = '<!-- /psmdb-e2e-history -->'
@Field def maxHistoryRuns = 20

String resultIcon(def result) {
    switch (result) {
        case "passed":  return "✅"
        case "failure": return "❌"
        case "error":   return "⚠️"
        default:        return "⏭️"
    }
}

void makeReport() {
    def wholeTestAmount = tests.size()
    def startedTestAmount = 0
    def failedTestAmount = 0
    def erroredTestAmount = 0
    def totalTestTime = 0
    def tableHeader = '| Test Name | Result | Time |\r\n| ----------- | -------- | ------ |'
    def shownRows = ''
    def collapsedRows = ''
    def passedAmount = 0
    def skippedAmount = 0
    def notPassed = []

    for (int i=0; i<tests.size(); i++) {
        def testName = tests[i]["name"]
        def testResult = tests[i]["result"]
        def testTime = tests[i]["time"]
        def testUrl = "${testUrlPrefix}/${env.GIT_BRANCH}/${env.GIT_SHORT_COMMIT}/${testName}.log"

        if (testTime instanceof Number) {
            totalTestTime += testTime
        }

        if (testResult != "skipped") {
            startedTestAmount++
        }
        if (testResult == "failure") {
            failedTestAmount++
        }
        if (testResult == "error") {
            erroredTestAmount++
        }
        def row = "\r\n| [" + testName + "](" + testUrl + ") | " + resultIcon(testResult) + " | " + formatTime(testTime) + " |"
        // Passed tests and tests that did not run in this build go into a collapsed table,
        // so the comment shows what needs attention.
        if (testResult == "passed" || testResult == "skipped") {
            collapsedRows += row
            if (testResult == "passed") {
                passedAmount++
            } else {
                skippedAmount++
            }
        } else {
            shownRows += row
            notPassed << testName
        }
    }
    if (shownRows) {
        TestsReport += tableHeader + shownRows + "\r\n\r\n"
    }
    if (collapsedRows) {
        def label = "${passedAmount} passed" + (skippedAmount ? ", ${skippedAmount} not run in this build" : "")
        TestsReport += "<details><summary>${label}</summary>\r\n\r\n" + tableHeader + collapsedRows + "\r\n\r\n</details>\r\n"
    }
    TestsReport = TestsReport + "\r\n| Summary | Value |\r\n| ------- | ----- |"
    TestsReport = TestsReport + "\r\n| Tests Run | $startedTestAmount/$wholeTestAmount |"
    TestsReport = TestsReport + "\r\n| Tests Failed | $failedTestAmount/$wholeTestAmount  |"
    TestsReport = TestsReport + "\r\n| Tests Errored | $erroredTestAmount/$wholeTestAmount  |"
    def jobDuration = formatTime(currentBuild.duration / 1000)
    def testTime = formatTime(totalTestTime)
    TestsReport = TestsReport + "\r\n| Job Duration | " + jobDuration + " |"
    TestsReport = TestsReport + "\r\n| Total Test Time | "  + testTime + " |"

    // No @mention here: the line is reposted with every report and would notify each time.
    def trigger = isCommentBuild() ? "`${env.GITHUB_COMMENT.trim().split('\n')[0].trim()}` by ${env.GITHUB_COMMENT_AUTHOR}" : "push"
    def finishedAt = sh(returnStdout: true, script: "date -u '+%Y-%m-%d %H:%M UTC'").trim()
    RunSummary = "${finishedAt}, `${env.GIT_SHORT_COMMIT}`, ${trigger}: ${passedAmount}/${startedTestAmount} passed"
    if (notPassed) {
        RunSummary += ", not passed: ${notPassed.join(', ')}"
    }
    RunSummary += ", job ${jobDuration}, test time ${testTime}"
    RunSummary += ", [build #${env.BUILD_NUMBER}](${env.BUILD_URL})"
}

boolean isReportComment(def comment) {
    return comment.user.equals('JNKPercona') && comment.body.contains(reportMarker)
}

// Earlier runs for the new report: the run line of the current report comment, then its history.
List earlierRuns() {
    def runs = []
    for (comment in pullRequest.comments) {
        if (!isReportComment(comment)) {
            continue
        }
        def body = comment.body
        def lines = []
        def runStart = body.indexOf(runLineMarker)
        if (runStart >= 0) {
            def runEnd = body.indexOf(' -->', runStart)
            if (runEnd > runStart) {
                lines << body.substring(runStart + runLineMarker.length(), runEnd).trim()
            }
        }
        def start = body.indexOf(historyStart)
        def end = body.indexOf(historyEnd)
        if (start >= 0 && end > start) {
            lines.addAll(body.substring(start + historyStart.length(), end).split('\n').collect { it.trim() }.findAll { it.startsWith('- ') }.collect { it.substring(2) })
        }
        // Several report comments can exist after an interrupted build; the newest one wins.
        runs = lines
    }
    return runs.size() > maxHistoryRuns ? runs.subList(0, maxHistoryRuns) : runs
}

String earlierRunsSection(List runs) {
    if (!runs) {
        return ''
    }
    def items = runs.collect { "- ${it}" }.join('\r\n')
    return "\r\n<details><summary>Earlier runs on this PR (${runs.size()})</summary>\r\n\r\n${historyStart}\r\n${items}\r\n${historyEnd}\r\n\r\n</details>\r\n"
}

// Deletes the Jenkins comments of earlier builds. keepReport leaves the e2e report comment, so
// the PR shows the last results while a new build runs.
void deleteJenkinsComments(boolean keepReport) {
    for (comment in pullRequest.comments) {
        if (comment.user.equals('JNKPercona') && !(keepReport && isReportComment(comment))) {
            println("delete comment by ${comment.user}")
            comment.delete()
        }
    }
}

void normalizeReports() {
    sh "mkdir -p e2e-tests/reports"

    for (int i = 0; i < tests.size(); i++) {
        def testName = tests[i]["name"]
        def testResult = tests[i]["result"]
        def testTime = tests[i]["time"] ?: 0

        if (testResult == "skipped") {
            continue
        }

        def xmlFile = "e2e-tests/reports/${testName}.xml"
        def htmlFile = "e2e-tests/reports/${testName}.html"

        // Always collapse to a single testcase per test so python (multi-method) and
        // bash-wrapper tests are counted identically in JUnit. Detail stays in the HTML.
        def failures = testResult == "failure" ? 1 : 0
        def errors = testResult == "error" ? 1 : 0
        def resultElement = ""
        if (testResult == "failure") {
            resultElement = '<failure message="Jenkins reported test failure">Jenkins reported this test as failed. See the HTML report for details.</failure>'
        } else if (testResult == "error") {
            resultElement = '<error message="Jenkins reported test error">Jenkins reported this test as errored (infrastructure/timeout). See the HTML report for details.</error>'
        }

        writeFile file: xmlFile, text: """<?xml version="1.0" encoding="utf-8"?>
<testsuites name="pytest tests">
<testsuite name="psmdb-e2e" errors="${errors}" failures="${failures}" skipped="0" tests="1" time="${testTime}">
<testcase classname="" name="${testName}" time="${testTime}">
${resultElement}
</testcase>
</testsuite>
</testsuites>"""

        if (!fileExists(htmlFile)) {
            def formattedTime = formatTime(testTime)
            def resultCapitalized
            def logMessage
            if (testResult == "failure") {
                resultCapitalized = "Failed"
                logMessage = "Test did not produce a report"
            } else if (testResult == "error") {
                resultCapitalized = "Error"
                logMessage = "Test errored (infrastructure/timeout) and did not produce a report"
            } else {
                resultCapitalized = "Passed"
                logMessage = "Test marked as passed (from previous run)"
            }

            writeFile file: htmlFile, text: """<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8"/>
<title id="head-title">${testName}.html</title>
</head>
<body>
<div id="data-container" data-jsonblob='{"environment": {"Note": "Placeholder report generated because the test report was missing"}, "tests": {"${testName}": [{"extras": [], "result": "${resultCapitalized}", "testId": "${testName}", "duration": "${formattedTime}", "resultsTableRow": ["<td class=\\"col-result\\">${resultCapitalized}</td>", "<td>-</td>", "<td class=\\"col-testId\\">${testName}</td>", "<td class=\\"col-duration\\">${formattedTime}</td>", "<td>-</td>"], "log": "${logMessage}"}]}}'></div>
</body>
</html>"""
        }
    }
}

void formatReportDuration(String htmlFile) {
    def marker = ' tests ran in '
    def suffix = ' seconds'
    def html = readFile(htmlFile)

    def valueStart = html.indexOf(marker)
    if (valueStart < 0) {
        return
    }
    valueStart += marker.length()

    def valueEnd = html.indexOf(suffix, valueStart)
    if (valueEnd < 0) {
        return
    }

    def formatted = formatTime(html.substring(valueStart, valueEnd))
    writeFile file: htmlFile, text: html.substring(0, valueStart) + formatted + html.substring(valueEnd + suffix.length())
}

boolean isClusterReachable(String clusterSuffix) {
    return sh(returnStatus: true, script: """
        export GKE_CLUSTER_NAME=${CLUSTER_NAME}-${clusterSuffix}
        export KUBECONFIG=/tmp/\$GKE_CLUSTER_NAME
        for attempt in 1 2; do
            if kubectl get nodes --request-timeout=60s; then
                exit 0
            fi
            if [ \${attempt} -eq 1 ]; then
                echo "Cluster \$GKE_CLUSTER_NAME is unreachable; retrying in 10 seconds"
                sleep 10
            fi
        done
        exit 1
    """) == 0
}

void clusterRunner(String cluster) {
    withCredentials([aws(credentialsId: 'AMI/OVF', accessKeyVariable: 'AWS_ACCESS_KEY_ID', secretKeyVariable: 'AWS_SECRET_ACCESS_KEY')]) {
        if (testsPerCluster > 1) {
            if (countSkippedTests() > 0 && currentBuild.nextBuild == null) {
                createCluster(cluster)
                startClusterLoad(cluster)
                try {
                    runTestSlots(cluster)
                } finally {
                    finishClusterLoad(cluster)
                }
                shutdownCluster(cluster)
            }
            return
        }

        def clusterCreated=0

        for (int i=0; i<tests.size(); i++) {
            if (tests[i]["result"] == "skipped" && currentBuild.nextBuild == null) {
                tests[i]["result"] = "failure"
                tests[i]["cluster"] = cluster
                if (clusterCreated == 0) {
                    createCluster(cluster)
                    clusterCreated++
                } else if (!isClusterReachable(cluster)) {
                    echo "Cluster ${CLUSTER_NAME}-${cluster} is unreachable, recreating it"
                    createCluster(cluster)
                }
                runTest(i)
            }
        }

        if (clusterCreated >= 1) {
            shutdownCluster(cluster)
        }
    }
}

// Runs up to testsPerCluster tests at the same time on one cluster. Each slot takes the next test it
// may start (claimNextTest), so a slot that finishes a short test starts the next one at once.
void runTestSlots(String cluster) {
    echo "Running up to ${testsPerCluster} tests at a time on cluster ${CLUSTER_NAME}-${cluster}"
    def branches = [:]
    def clusterName = "${CLUSTER_NAME}-${cluster}"
    // A slot that waits sleeps in one labeled step (waitForSlotChange). It wakes up when the guard
    // state says free or when a test on the cluster finished: every slot touches this file then.
    def stateFile = "${clusterLoadSamples(cluster)}.busy"
    def staleSeconds = 3 * loadIntervalSeconds + 40
    def finishedMarker = "${env.WORKSPACE}/slots-${clusterName}.finished"
    for (int i = 1; i <= testsPerCluster; i++) {
        def slot = "${cluster}-slot${i}".toString()
        branches[slot] = {
            def loadWait = 0
            def lastState = null
            while (currentBuild.nextBuild == null) {
                def checked = loadCheckDue(cluster)
                def busy = checked ? clusterBusyReason(cluster, lastState) : null
                lastState = null
                def testId = claimNextTest(cluster, checked, busy)
                def note = takeStartGuardNote(cluster)
                if (note) {
                    echo "${CLUSTER_NAME}-${cluster}: ${note}"
                }
                if (testId == null) {
                    break
                }
                if (testId < 0) {
                    // Tests are left, but an ownCluster test or a lock (-1), the cluster load (-2) or a
                    // test that just started (-3) keeps this slot waiting. loadWait counts this slot's
                    // own waits, so the tests' waits do not add up to the cluster's wait total.
                    if (testId == -3) {
                        def left = rampUpLeftSeconds(cluster)
                        waitForSlotChange("${slot}: waiting ${left}s after the previous start on ${clusterName}", left)
                        continue
                    }
                    if (testId == -2) {
                        def waitStart = new Date().getTime()
                        lastState = waitForSlotChange("${slot}: waiting for the cluster load (${busy})", 300,
                            stateFile, staleSeconds, finishedMarker)
                        loadWait += ((new Date().getTime() - waitStart) / 1000L) as Integer
                        continue
                    }
                    // A lock can be held by a test on another cluster, which does not touch this
                    // cluster's marker: check again after a minute at most.
                    waitForSlotChange("${slot}: waiting for an ownCluster test or a lock", 60, '', 0, finishedMarker)
                    continue
                }
                def waited = loadWait
                loadWait = 0
                try {
                    runSlotTest(testId, slot, waited)
                } finally {
                    markTestFinished(testId)
                }
                sh(label: "${slot}: ${tests[testId].name} finished", script: "touch '${finishedMarker}'")
            }
        }
    }
    parallel branches
}

// Waits up to maxSeconds in one labeled step, so a waiting slot is one row in the step list
// instead of a Sleep and a Read file row every 30s. Ends early when stateFile holds a recent "free"
// or "unknown" state (newer than staleSeconds), or when finishedMarker changes. Returns the last
// state line for clusterBusyReason, or null.
String waitForSlotChange(String label, Integer maxSeconds, String stateFile = '', Integer staleSeconds = 0, String finishedMarker = '') {
    def output = ''
    withEnv(["WAIT_MAX=${maxSeconds > 0 ? maxSeconds : 1}", "WAIT_STATE=${stateFile}", "WAIT_STALE_SECONDS=${staleSeconds}", "WAIT_MARKER=${finishedMarker}"]) {
        output = sh(label: label, returnStdout: true, script: '''
            set +x
            ref=$(mktemp)
            end=$(($(date +%s) + WAIT_MAX))
            while :; do
                now=$(date +%s)
                if [ -n "$WAIT_STATE" ] && [ -f "$WAIT_STATE" ]; then
                    read -r epoch state < "$WAIT_STATE" || true
                    case "$epoch" in '' | *[!0-9]*) epoch=0 ;; esac
                    if [ "$epoch" -ge $((now - WAIT_STALE_SECONDS)) ] && { [ "$state" = free ] || [ "$state" = unknown ]; }; then
                        break
                    fi
                fi
                if [ -n "$WAIT_MARKER" ] && [ -n "$(find "$WAIT_MARKER" -newer "$ref" 2>/dev/null)" ]; then
                    break
                fi
                left=$((end - now))
                if [ "$left" -le 0 ]; then
                    break
                fi
                if [ "$left" -gt 10 ]; then
                    left=10
                fi
                sleep "$left"
            done
            rm -f "$ref"
            if [ -n "$WAIT_STATE" ]; then
                cat "$WAIT_STATE" 2>/dev/null || true
            fi
        ''').trim()
    }
    return output ?: null
}

// One test in a slot. It gets its own kubeconfig and helm home, and must not delete what the
// tests next to it use:
// - DELETE_CRD_ON_START=0: the CRD stays.
// - CLEAN_NAMESPACE=0: with 1, a starting test deletes every namespace on the cluster.
// - SKIP_DELETE=1: the teardown would also remove cert-manager and the RBAC. cleanupSlotTest
//   deletes only this test's namespaces instead.
// - E2E_NAMESPACE_OWNER: the test helpers label every namespace they create with it, so
//   cleanupSlotTest finds them whatever their names.
// - Cluster-wide: a test that shares the cluster gets its own operator namespace
//   <test>-<hex>-op, and SHARED_CLUSTER=1 makes that operator use its own ClusterRole and
//   ClusterRoleBinding and watch only the test namespace.
// A test that fails next to other tests is retried once, alone on a cluster, so a failure caused
// by sharing does not fail the build, and "passed alone" shows which tests need ownCluster.
void runSlotTest(Integer testId, String slot, Integer loadWaitSeconds) {
    def test = tests[testId]
    def testName = test.name
    def clusterKubeconfig = "/tmp/${CLUSTER_NAME}-${test.cluster}"
    def slotDir = "/tmp/${CLUSTER_NAME}-${slot}"
    def suffix = sh(label: "${slot}: random suffix for ${testName}", script: "head -c 3 /dev/urandom | od -An -tx1 | tr -d ' \\n'", returnStdout: true).trim()
    def namespaceOwner = "${testName}-${suffix}"
    def operatorNs = test.ownCluster ? 'psmdb-operator' : "${testName}-${suffix}-op"
    // One folder per attempt: finishSlotAllureResults labels its results with the cluster and slot.
    def allureDir = "e2e-tests/allure-results-slots/${testName}-${new Date().getTime()}"

    sh label: "${slot}: kubeconfig and helm home for ${testName}", script: """
        rm -rf '${slotDir}'
        mkdir -p '${slotDir}'
        cp '${clusterKubeconfig}' '${slotDir}/kubeconfig'
    """
    if (test.ownCluster) {
        // Nothing else runs on the cluster, so every namespace that is new after the test is its own.
        sh label: "${slot}: namespaces before ${testName}", script: """
            KUBECONFIG='${clusterKubeconfig}' kubectl get namespaces --request-timeout=10s --no-headers \
                -o custom-columns=NAME:.metadata.name > '${slotDir}/namespaces-before' || true
        """
    }
    def slotExports = """
        export KUBECONFIG='${slotDir}/kubeconfig'
        export HELM_CONFIG_HOME='${slotDir}/helm'
        export HELM_CACHE_HOME='${slotDir}/helm-cache'
        export DELETE_CRD_ON_START=0
        export CLEAN_NAMESPACE=0
        export SKIP_DELETE=1
        export OPERATOR_NS='${operatorNs}'
        export ALLURE_RESULTS_DIR='${allureDir}'
        export E2E_NAMESPACE_OWNER='${namespaceOwner}'
        ${test.ownCluster ? '' : 'export SHARED_CLUSTER=1'}
    """

    runTest(testId, slotExports, operatorNs, false)

    def failed = test.result != 'passed'
    if (failed && !test.ownCluster && currentBuild.nextBuild == null) {
        echo "The $testName test failed next to other tests, it will be retried alone on a cluster"
        // Keep the log of this attempt: the retry writes the test's log again.
        sh label: "Keep the shared-cluster logs of ${testName}", script: """
            cp e2e-tests/logs/${testName}.log e2e-tests/logs/${testName}-shared.log 2>/dev/null || true
            cp e2e-tests/logs/${testName}-debug.log e2e-tests/logs/${testName}-shared-debug.log 2>/dev/null || true
        """
        pushLogFile("${testName}-shared")
        pushLogFile("${testName}-shared-debug")
        test.sharedTime = test.time
        test.requeueAlone = true
    } else {
        if (test.retriedAlone) {
            test.time = (test.time as Double) + (test.sharedTime as Double)
            if (!failed) {
                echo "The $testName test passed alone after it failed next to other tests. If this repeats, check the cluster load and the timeline; tag it ownCluster or with a lock in e2e-tests/tests.yaml only for cluster-wide state"
            }
        }
        if (failed) {
            markTestFailed(testName)
            currentBuild.result = 'FAILURE'
        }
    }

    try {
        cleanupSlotTest(clusterKubeconfig, testName, test.ownCluster, namespaceOwner, slotDir, (test.locks ?: []).contains('vault'))
    } catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        throw exc
    } catch (cleanupErr) {
        echo "Warning: failed to clean up after ${testName}: ${cleanupErr}"
    }
    finishSlotAllureResults(allureDir, test.cluster, slot, "${slotDir}/cleanup.log", loadWaitSeconds)
}

// Frees the cluster for the next tests. Runs after every test, also a failed one, whose own
// teardown may not have run.
// - The test's namespaces: those labeled with its E2E_NAMESPACE_OWNER, those named
//   <test>-<hex>..., and after a test that ran alone every namespace that is new since it started.
//   Only the operator's own resources get their finalizers removed: they keep a namespace
//   Terminating.
// - In cluster-wide runs, its ClusterRole and ClusterRoleBinding.
// - After a test with the vault lock, the cluster-scoped parts of the Vault chart.
// - After a test that ran alone, what it may have installed for the whole cluster: its operator,
//   which watches every namespace; cert-manager (other tests expect the operator to issue its own
//   certificates, which it does only without cert-manager); the VPA CRDs and recommender (the
//   operator watches VerticalPodAutoscalers in every namespace once the CRD exists); chaos-mesh;
//   the PMM server RBAC.
void cleanupSlotTest(String kubeconfig, String testName, Boolean ownCluster, String namespaceOwner, String slotDir, Boolean vaultLock) {
    withEnv(["KUBECONFIG=${kubeconfig}", "TEST_NAME=${testName}", "OWN_CLUSTER=${ownCluster ? 1 : 0}",
             "NAMESPACE_OWNER=${namespaceOwner}", "SLOT_DIR=${slotDir}", "VAULT_LOCK=${vaultLock ? 1 : 0}"]) {
        sh label: "Clean up after ${testName}", script: '''
            set +e
            # The log, with the commands, is also attached to the test in the Allure report.
            cleanup() {
                if ! kubectl get --raw='/healthz' --request-timeout=5s >/dev/null 2>&1; then
                    echo "Skipping the cleanup after $TEST_NAME: the cluster is not reachable"
                    return 0
                fi

                list_namespaces() {
                    kubectl get namespaces --request-timeout=10s --no-headers -o custom-columns=NAME:.metadata.name "$@"
                }
                resources=$(kubectl api-resources --api-group=psmdb.percona.com --namespaced -o name --request-timeout=10s | paste -sd, -)
                {
                    list_namespaces -l "e2e.percona.com/owner=$NAMESPACE_OWNER"
                    list_namespaces | grep -E "^${TEST_NAME}-[0-9a-f]+(-.*)?\\$"
                    if [ "$OWN_CLUSTER" = 1 ] && [ -s "$SLOT_DIR/namespaces-before" ]; then
                        # psmdb-operator and cert-manager are removed below, in order.
                        list_namespaces | grep -vxF -f "$SLOT_DIR/namespaces-before" \
                            | grep -vE '^(kube-.*|gke-.*|gmp-.*|default|psmdb-operator|cert-manager)$'
                    fi
                } | sort -u | while read -r namespace; do
                        echo "Deleting namespace: $namespace"
                        if [ -n "$resources" ]; then
                            kubectl get "$resources" -n "$namespace" -o name --request-timeout=10s 2>/dev/null \
                                | while read -r object; do
                                    kubectl patch "$object" -n "$namespace" --type=merge -p '{"metadata":{"finalizers":[]}}' --request-timeout=10s
                                done
                        fi
                        kubectl delete namespace "$namespace" --wait=false --request-timeout=10s
                    done
                kubectl get clusterrole,clusterrolebinding --request-timeout=10s -o name \
                    | grep -E -- "-${TEST_NAME}-[0-9a-f]+-op\\$" \
                    | xargs -r kubectl delete --ignore-not-found --wait=false --request-timeout=10s

                if [ "$VAULT_LOCK" = 1 ]; then
                    kubectl delete clusterrole,clusterrolebinding,mutatingwebhookconfiguration \
                        -l 'app.kubernetes.io/instance in (vault-service,users-vault-service)' \
                        --ignore-not-found --request-timeout=30s
                fi

                if [ "$OWN_CLUSTER" != 1 ]; then
                    return 0
                fi
                kubectl delete namespace psmdb-operator --ignore-not-found --timeout=120s
                kubectl delete clusterrolebinding service-account-percona-server-mongodb-operator --ignore-not-found --request-timeout=30s
                kubectl delete clusterrole percona-server-mongodb-operator --ignore-not-found --request-timeout=30s

                selector=app.kubernetes.io/instance=cert-manager
                if kubectl get namespace cert-manager --request-timeout=10s >/dev/null 2>&1 \
                    || [ -n "$(kubectl get crd -l "$selector" -o name --request-timeout=10s 2>/dev/null)" ]; then
                    echo "Removing cert-manager left by $TEST_NAME"
                    kubectl delete mutatingwebhookconfiguration,validatingwebhookconfiguration -l "$selector" --ignore-not-found --request-timeout=30s
                    kubectl delete clusterrole,clusterrolebinding -l "$selector" --ignore-not-found --request-timeout=30s
                    kubectl delete role,rolebinding -n kube-system -l "$selector" --ignore-not-found --request-timeout=30s
                    # Wait: the operator decides how to issue certificates by whether these CRDs exist.
                    kubectl delete crd -l "$selector" --ignore-not-found --timeout=180s
                    kubectl delete namespace cert-manager --ignore-not-found --timeout=180s
                fi

                kubectl delete crd verticalpodautoscalers.autoscaling.k8s.io verticalpodautoscalercheckpoints.autoscaling.k8s.io \
                    --ignore-not-found --timeout=120s
                kubectl delete deployment vpa-recommender -n kube-system --ignore-not-found --request-timeout=30s

                kubectl get mutatingwebhookconfiguration,validatingwebhookconfiguration,clusterrole,clusterrolebinding \
                    -o name --request-timeout=10s | grep -E 'chaos-mesh|/validate-auth$' \
                    | xargs -r kubectl delete --ignore-not-found --request-timeout=30s
                for crd in $(kubectl get crd -o name --request-timeout=10s | grep -E '\\.chaos-mesh\\.org$'); do
                    kubectl get "${crd#*/}" --all-namespaces --no-headers --request-timeout=10s \
                        -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name 2>/dev/null \
                        | while read -r namespace name; do
                            kubectl patch "${crd#*/}" "$name" -n "$namespace" --type=merge -p '{"metadata":{"finalizers":[]}}' --request-timeout=10s
                        done
                    kubectl delete "$crd" --ignore-not-found --timeout=60s
                done

                kubectl delete clusterrole,clusterrolebinding monitoring --ignore-not-found --request-timeout=30s
                kubectl delete clusterrolebinding pmm-psmdb-operator-cluster-wide --ignore-not-found --request-timeout=30s
            }
            cleanup > "$SLOT_DIR/cleanup.log" 2>&1
            cat "$SLOT_DIR/cleanup.log"
            exit 0
        '''
    }
}

// The next test id for a slot, null when no test is left, or a wait: -1 an ownCluster test or a
// lock, -2 the cluster load, -3 the ramp-up after the previous start.
// - A waiting ownCluster test stops busy clusters from starting others, so it is not starved.
// - The guard applies only next to running tests: an empty cluster always starts one.
@NonCPS
Integer claimNextTest(String cluster, Boolean loadChecked, String busyReason) {
    synchronized (tests) {
        def guard = startGuard(cluster)
        def id = pickNextTest(cluster, loadChecked, busyReason, guard)
        if (id != -2 && id != -3 && guard.waitingSince != null) {
            guard.waitedMillis += new Date().getTime() - guard.waitingSince
            guard.waitingSince = null
            guard.note = id == null ? 'stopped waiting for the load, no test left' :
                (id >= 0 ? 'starting tests again' : 'stopped waiting for the load, a lock or an ownCluster test is next')
        }
        return id
    }
}

// claimNextTest without the lock and the end of a load wait. The caller holds the tests lock.
@NonCPS
Integer pickNextTest(String cluster, Boolean loadChecked, String busyReason, Map guard) {
    def running = []
    def held = []
    def pending = false
    for (test in tests) {
        if (test.result == 'skipped') {
            pending = true
        } else if (test.running && test.cluster == cluster) {
            running << test
            for (lock in (test.locks ?: [])) {
                held << lock
            }
        }
    }
    if (!pending) {
        return null
    }
    for (test in running) {
        if (test.ownCluster) {
            return -1
        }
    }

    def now = new Date().getTime()
    for (int group = 0; group < 3; group++) {
        for (int i = 0; i < tests.size(); i++) {
            def test = tests[i]
            def testGroup = test.ownCluster ? 0 : (test.locks ? 1 : 2)
            if (test.result != 'skipped' || testGroup != group) {
                continue
            }
            if (test.ownCluster) {
                if (running) {
                    return -1
                }
            } else if ((test.locks ?: []).any { held.contains(it) }) {
                continue
            }
            if (running) {
                if (busyReason) {
                    if (guard.waitingSince == null) {
                        guard.waitingSince = now
                        guard.waits++
                        guard.note = "not starting a test, ${busyReason}".toString()
                    }
                    return -2
                }
                if (!loadChecked || now - guard.lastStart < admitAfterStartSeconds * 1000L) {
                    return -3
                }
            }
            guard.lastStart = now
            test.result = 'failure'
            test.cluster = cluster
            test.running = true
            return i
        }
    }
    return -1
}

// Clears running under the lock. A test marked for a retry alone goes back to the queue as an
// ownCluster test here, after running is cleared, so no slot claims the retry while this slot
// still counts the test as running.
@NonCPS
void markTestFinished(Integer testId) {
    synchronized (tests) {
        def test = tests[testId]
        test.running = false
        if (test.requeueAlone) {
            test.requeueAlone = false
            test.retriedAlone = true
            test.ownCluster = true
            test.result = 'skipped'
        }
    }
}

@NonCPS
Integer countSkippedTests() {
    synchronized (tests) {
        return tests.count { it.result == 'skipped' } as Integer
    }
}

// operatorNs: the namespace of the test's operator, or '' to find it.
void collectDebugLogs(String testName, String clusterSuffix, String operatorNs) {
    try {
        sh label: "Collect debug logs for ${testName}", script: """
            export KUBECONFIG=/tmp/${CLUSTER_NAME}-${clusterSuffix}
            export PYTEST_NAMESPACE_FILE=/tmp/pytest_current_namespace-${testName}-${clusterSuffix}
            DEBUG_LOG=e2e-tests/logs/${testName}-debug.log

            {
                echo "=== DEBUG LOGS FOR ${testName} (collected at \$(date -u)) ==="

                NAMESPACE=""
                if [ -f "\$PYTEST_NAMESPACE_FILE" ]; then
                    NAMESPACE=\$(cat "\$PYTEST_NAMESPACE_FILE" | tail -1)
                fi
                if [ -z "\$NAMESPACE" ]; then
                    NAMESPACE=\$(kubectl get namespaces --no-headers 2>/dev/null | awk '{print \$1}' | grep -E '^${testName}-[0-9a-f]+\$' | head -1)
                fi
                if [ -z "\$NAMESPACE" ]; then
                    NAMESPACE=\$(kubectl get namespaces --no-headers 2>/dev/null | awk '{print \$1}' | grep -vE '^kube-|^default\$|^gke-|^gmp-' | head -1)
                fi
                echo "Namespace: \$NAMESPACE"

                echo ""
                echo "=== PSMDB Objects ==="
                kubectl get psmdb --all-namespaces -o wide 2>&1 || true

                if [ -n "\$NAMESPACE" ]; then
                    echo ""
                    echo "=== PSMDB Describe ==="
                    for obj in \$(kubectl get psmdb -n "\$NAMESPACE" -o name 2>/dev/null); do
                        echo "--- \$obj ---"
                        kubectl describe -n "\$NAMESPACE" "\$obj" 2>&1 || true
                    done

                    echo ""
                    echo "=== StatefulSets ==="
                    kubectl get sts -n "\$NAMESPACE" -o wide 2>&1 || true
                    for obj in \$(kubectl get sts -n "\$NAMESPACE" -o name 2>/dev/null); do
                        echo "--- \$obj ---"
                        kubectl describe -n "\$NAMESPACE" "\$obj" 2>&1 || true
                    done

                    echo ""
                    echo "=== Pods ==="
                    kubectl get pods -n "\$NAMESPACE" -o wide 2>&1 || true

                    echo ""
                    echo "=== Pod Events ==="
                    kubectl get events -n "\$NAMESPACE" --sort-by='.lastTimestamp' 2>&1 || true

                    echo ""
                    echo "=== Operator Logs (last 100 lines) ==="
                    OPERATOR_NS='${operatorNs}'
                    if [ -z "\$OPERATOR_NS" ]; then
                        OPERATOR_NS=\$(kubectl get deployments --all-namespaces 2>/dev/null | grep percona-server-mongodb-operator | awk '{print \$1}' | head -1)
                    fi
                    if [ -n "\$OPERATOR_NS" ]; then
                        OPERATOR_POD=\$(kubectl get pods -n "\$OPERATOR_NS" -l name=percona-server-mongodb-operator -o name 2>/dev/null | head -1)
                        if [ -n "\$OPERATOR_POD" ]; then
                            kubectl logs -n "\$OPERATOR_NS" "\$OPERATOR_POD" --tail=100 2>&1 || true
                        fi
                    fi
                fi

                echo ""
                echo "=== Cert-Manager Resources ==="
                kubectl get crd 2>/dev/null | grep cert-manager || echo "No cert-manager CRDs"
                kubectl get validatingwebhookconfiguration 2>/dev/null | grep cert-manager || echo "No cert-manager validating webhooks"
                kubectl get mutatingwebhookconfiguration 2>/dev/null | grep cert-manager || echo "No cert-manager mutating webhooks"
            } > "\$DEBUG_LOG" 2>&1
        """
    } catch (debugExc) {
        echo "Failed to collect debug logs for $testName: ${debugExc.message}"
    }
}

void runTest(Integer TEST_ID) {
    runTest(TEST_ID, '', '', true)
}

// slotExports: shell exports for a test that shares the cluster (runSlotTest).
// failBuild: false when the caller decides the build result, after a possible retry.
void runTest(Integer TEST_ID, String slotExports, String operatorNs, Boolean failBuild) {
    def testName = tests[TEST_ID]["name"]
    def clusterSuffix = tests[TEST_ID]["cluster"]
    def timeStart = new Date().getTime()

    try {
        echo "The $testName test was started on cluster ${CLUSTER_NAME}-${clusterSuffix} !"
        tests[TEST_ID]["result"] = "failure"

        timeout(time: 100, unit: 'MINUTES') {
            withCredentials([string(credentialsId: 'GCP_PROJECT_ID', variable: 'GCP_PROJECT')]) {
                sh label: "${testName} on ${CLUSTER_NAME}-${clusterSuffix}", script: """
                    export DEBUG_TESTS=1
                    export SKIP_DELETE=0
                    export COLUMNS=200
                    export KUBECONFIG=/tmp/${CLUSTER_NAME}-${clusterSuffix}
                    export PYTEST_NAMESPACE_FILE=/tmp/pytest_current_namespace-${testName}-${clusterSuffix}
                    export GCP_PROJECT=\$GCP_PROJECT
                    export GCS_WI_SERVICE_ACCOUNT=percona-psmdb-operator-wi@\$GCP_PROJECT.iam.gserviceaccount.com
                    export PATH="\$HOME/.local/bin:\$PATH"
                    ${slotExports}
                    mkdir -p e2e-tests/logs
                    bash -o pipefail <<BASH
                    {
                        make e2e-test TEST=${testName}
                    } 2>&1 | tee e2e-tests/logs/${testName}.log
BASH
                """
            }
        }
        pushArtifactFile("${env.GIT_BRANCH}-${env.GIT_SHORT_COMMIT}-$testName")
        clearTestFailed(testName)
        tests[TEST_ID]["result"] = "passed"
    }
    catch (org.jenkinsci.plugins.workflow.steps.FlowInterruptedException exc) {
        // A per-test timeout is an environment/hang problem, not a test assertion
        // failure: record it as an error and keep the rest of the suite running.
        // Any other interruption (user abort, newer/superseded build) is propagated
        // so the build aborts cleanly.
        def timedOut = exc.causes.any { it.class.name.contains('ExceededTimeout') }
        if (timedOut) {
            long elapsedMin = ((long)(new Date().getTime() - timeStart)).intdiv(60000)
            echo "Test $testName timed out after ${elapsedMin} minutes!"
            collectDebugLogs(testName, clusterSuffix, operatorNs)
            tests[TEST_ID]["result"] = "error"
            if (failBuild) {
                markTestFailed(testName)
                currentBuild.result = 'FAILURE'
            }
        } else {
            echo "Test $testName was interrupted (build aborted/superseded)!"
            throw exc
        }
    }
    catch (exc) {
        // When a timeout aborts the sh step the shell is killed with SIGTERM and the
        // step can surface as a plain "exit code 143" error before the timeout's
        // FlowInterruptedException propagates. Treat 143 as a timeout/termination
        // (error), not a test assertion failure, so the report shows the right icon.
        long elapsedMin = ((long)(new Date().getTime() - timeStart)).intdiv(60000)
        if (exc.message?.contains('exit code 143')) {
            echo "Test $testName was terminated (exit 143) after ${elapsedMin} minutes - treating as timeout/error!"
            collectDebugLogs(testName, clusterSuffix, operatorNs)
            tests[TEST_ID]["result"] = "error"
        } else {
            echo "Test $testName has failed after ${elapsedMin} minutes!"
            collectDebugLogs(testName, clusterSuffix, operatorNs)
            tests[TEST_ID]["result"] = "failure"
        }
        if (failBuild) {
            markTestFailed(testName)
            currentBuild.result = 'FAILURE'
        }
    }
    finally {
        def timeStop = new Date().getTime()
        def durationSec = (timeStop - timeStart) / 1000
        tests[TEST_ID]["time"] = durationSec
        pushLogFile("$testName")
        pushLogFile("${testName}-debug")
        long totalSec = ((long)(timeStop - timeStart)).intdiv(1000)
        long mins = totalSec.intdiv(60)
        long secs = totalSec % 60
        echo "The $testName test was finished in ${totalSec}s (${mins}m ${secs}s)!"
    }
}

void prepareNode() {
    sh """
        sudo curl -sLo /usr/local/bin/kubectl https://dl.k8s.io/release/\$(curl -Ls https://dl.k8s.io/release/stable.txt)/bin/linux/amd64/kubectl && sudo chmod +x /usr/local/bin/kubectl
        kubectl version --client --output=yaml

        curl -fsSL https://get.helm.sh/helm-v3.20.0-linux-amd64.tar.gz | sudo tar -C /usr/local/bin --strip-components 1 -xzf - linux-amd64/helm

        sudo curl -fsSL https://github.com/mikefarah/yq/releases/download/v4.48.1/yq_linux_amd64 -o /usr/local/bin/yq && sudo chmod +x /usr/local/bin/yq
        sudo curl -fsSL https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux64 -o /usr/local/bin/jq && sudo chmod +x /usr/local/bin/jq

        sudo tee /etc/yum.repos.d/google-cloud-sdk.repo << EOF
[google-cloud-cli]
name=Google Cloud CLI
baseurl=https://packages.cloud.google.com/yum/repos/cloud-sdk-el9-x86_64
enabled=1
gpgcheck=1
repo_gpgcheck=0
gpgkey=https://packages.cloud.google.com/yum/doc/rpm-package-key.gpg
EOF
        sudo yum install -y google-cloud-cli google-cloud-cli-gke-gcloud-auth-plugin

        curl -sL https://github.com/mitchellh/golicense/releases/latest/download/golicense_0.2.0_linux_x86_64.tar.gz | sudo tar -C /usr/local/bin -xzf - golicense

        curl -LsSf https://astral.sh/uv/install.sh | sh
        export PATH="\$HOME/.local/bin:\$PATH"
        uv sync --locked
    """
    installAzureCLI()
    azureAuth()
}

void azureAuth() {
    withCredentials([azureServicePrincipal('PERCONA-OPERATORS-SP')]) {
        sh '''
            az login --service-principal -u "$AZURE_CLIENT_ID" -p "$AZURE_CLIENT_SECRET" -t "$AZURE_TENANT_ID"  --allow-no-subscriptions
            az account set -s "$AZURE_SUBSCRIPTION_ID"
        '''
    }
}

void installAzureCLI() {
    sh """
        if ! command -v az &>/dev/null; then
            echo "Installing Azure CLI for Hetzner instances..."
            sudo rpm --import https://packages.microsoft.com/keys/microsoft.asc
            cat <<EOF | sudo tee /etc/yum.repos.d/azure-cli.repo
[azure-cli]
name=Azure CLI
baseurl=https://packages.microsoft.com/yumrepos/azure-cli
enabled=1
gpgcheck=1
gpgkey=https://packages.microsoft.com/keys/microsoft.asc
EOF
            sudo dnf install azure-cli -y
        fi
    """
}

boolean isManualBuild() {
    def causes = currentBuild.getBuildCauses('hudson.model.Cause$UserIdCause')
    return !causes.isEmpty()
}

def skipRequested() {
    if (hasLabel('skip-e2e-tests')) {
        echo "PR has the 'skip-e2e-tests' label. Skipping e2e tests."
        return true
    }
    if (hasLabel(targetedTestsLabel)) {
        echo "PR has the '${targetedTestsLabel}' label. Push builds skip e2e tests; comment '/run <test> ...' to run tests or '/retest' to run the ones that did not pass."
        return true
    }
    return false
}

@Field def needToRunTests = true
void checkE2EIgnoreFiles() {
    if (isManualBuild() || isCommentBuild()) {
        echo "This is a manual rebuild or a /run or /retest comment. Forcing pipeline execution."
        return
    }

    def e2eignoreFile = ".e2eignore"
    if ( ! fileExists(e2eignoreFile) ) {
        echo "No $e2eignoreFile file found. Proceeding with execution."
        return
    }

    def excludedFiles = readFile(e2eignoreFile).split('\n').collect{it.trim()}
    def lastProcessedCommitFile = "last-processed-commit.txt"
    def lastProcessedCommitHash = ""

    def build = currentBuild.previousBuild
    while (build != null) {
        try {
            echo "Checking previous build: #$build.number"
            copyArtifacts(projectName: env.JOB_NAME, selector: specific("$build.number"), filter: lastProcessedCommitFile)
            lastProcessedCommitHash = readFile(lastProcessedCommitFile).trim()
            echo "Last processed commit hash: $lastProcessedCommitHash"
            break
        } catch (Exception e) {
            echo "No $lastProcessedCommitFile found in build $build.number. Checking earlier builds."
        }
        build = build.previousBuild
    }

    if (lastProcessedCommitHash == "") {
        echo "This is the first run. Using merge base as the starting point for the diff."
        changedFiles = sh(script: "git diff --name-only \$(git merge-base HEAD origin/$CHANGE_TARGET)", returnStdout: true).trim().split('\n').findAll{it}
    } else {
        def commitExists = sh(script: "git cat-file -e $lastProcessedCommitHash 2>/dev/null", returnStatus: true) == 0
        if (commitExists) {
            echo "Processing changes since last processed commit: $lastProcessedCommitHash"
            changedFiles = sh(script: "git diff --name-only $lastProcessedCommitHash HEAD", returnStdout: true).trim().split('\n').findAll{it}
        } else {
            echo "Commit hash $lastProcessedCommitHash does not exist in the current repository. Using merge base as the starting point for the diff."
            changedFiles = sh(script: "git diff --name-only \$(git merge-base HEAD origin/$CHANGE_TARGET)", returnStdout: true).trim().split('\n').findAll{it}
        }
    }

    echo "Excluded files: $excludedFiles"
    echo "Changed files: $changedFiles"

    // Use placeholder so the * in ".*" (from **) is not replaced by [^/]*
    def excludedFilesRegex = excludedFiles.collect{
        it.replace("**", ".__STARSTAR__").replace("*", "[^/]*").replace(".__STARSTAR__", ".*")
    }
    needToRunTests = !changedFiles.every{changed -> excludedFilesRegex.any{regex -> changed ==~ regex}}

    if (skipRequested()) {
        def ignoredOnly = !needToRunTests
        needToRunTests = false
        if (!hasLabel('skip-e2e-tests')) {
            if (ignoredOnly && currentBuild.previousBuild?.result == 'SUCCESS') {
                echo "All changed files are e2eignore files, and the previous build passed. Keeping the PR check green."
            } else {
                requireTargetedRun()
            }
        }
        recordProcessedCommit(lastProcessedCommitFile)
        return
    }
    if (needToRunTests) {
        echo "Some changed files are outside of the e2eignore list. Proceeding with execution."
    } else {
        if (currentBuild.previousBuild?.result != 'SUCCESS' && currentBuild.number != 1) {
            echo "All changed files are e2eignore files, and previous build was unsuccessful. Propagating previous state."
            currentBuild.result = currentBuild.previousBuild?.result
            error "Skipping execution as non-significant changes detected and previous build was unsuccessful."
        } else {
            echo "All changed files are e2eignore files. Aborting pipeline execution."
        }
    }

    recordProcessedCommit(lastProcessedCommitFile)
}

void recordProcessedCommit(String lastProcessedCommitFile) {
    sh """
        echo \$(git rev-parse HEAD) > $lastProcessedCommitFile
    """
    archiveArtifacts "$lastProcessedCommitFile"
}

def isPRJob = false
if (env.CHANGE_URL) {
    isPRJob = true
}

pipeline {
    environment {
        CLOUDSDK_CORE_DISABLE_PROMPTS = 1
        CLEAN_NAMESPACE = 1
        OPERATOR_NS = 'psmdb-operator'
        GIT_SHORT_COMMIT = sh(script: 'git rev-parse --short HEAD', returnStdout: true).trim()
        VERSION = "${env.GIT_BRANCH}-${env.GIT_SHORT_COMMIT}"
        CLUSTER_NAME = sh(script: "echo jen-psmdb-${env.CHANGE_ID}-${GIT_SHORT_COMMIT}-${env.BUILD_NUMBER} | tr '[:upper:]' '[:lower:]'", returnStdout: true).trim()
        AUTHOR_NAME = sh(script: "echo ${CHANGE_AUTHOR_EMAIL} | awk -F'@' '{print \$1}'", returnStdout: true).trim()
    }
    agent {
        label 'docker-x64-min'
    }
    options {
        disableConcurrentBuilds(abortPrevious: true)
        copyArtifactPermission("$JOB_NAME/PR-*")
    }
    triggers {
        // Only well-formed commands start a build (and stop the running one); see parseRunComment.
        issueCommentTrigger('(?s)^\\s*(/retest|/run([ \\t]+((tests?|groups?)=)?[a-z0-9][a-z0-9-]*(,[a-z0-9][a-z0-9-]*)*,?)*)[ \\t]*(\\r?\\n.*)?$')
    }
    stages {
        stage('Check Ignore Files') {
            when {
                expression {
                    isPRJob
                }
            }
            steps {
                readRunComment()
                checkE2EIgnoreFiles()
            }
        }
        stage('Prepare') {
            when {
                expression {
                    isPRJob && needToRunTests
                }
            }
            steps {
                prepareNode()
                initTests()
                script {
                    if (AUTHOR_NAME == 'null') {
                        AUTHOR_NAME = sh(script: "git show -s --pretty=%ae | awk -F'@' '{print \$1}'", returnStdout: true).trim()
                    }
                    deleteJenkinsComments(true)
                }
                withCredentials([file(credentialsId: 'cloud-secret-file-psmdb', variable: 'CLOUD_SECRET_FILE')]) {
                    sh '''
                        cp $CLOUD_SECRET_FILE e2e-tests/conf/cloud-secret.yml
                    '''
                }
                deleteOldClusters("jen-psmdb-$CHANGE_ID")
            }
        }
        stage('Build docker image') {
            when {
                expression {
                    isPRJob && needToRunTests
                }
            }
            steps {
                withCredentials([usernamePassword(credentialsId: 'hub.docker.com', passwordVariable: 'PASS', usernameVariable: 'USER')]) {
                    sh '''
                        DOCKER_TAG=perconalab/percona-server-mongodb-operator:$VERSION
                        docker_tag_file='./results/docker/TAG'
                        mkdir -p $(dirname ${docker_tag_file})
                        echo ${DOCKER_TAG} > "${docker_tag_file}"
                            sg docker -c "
                                echo '\$PASS' | docker login -u '\$USER' --password-stdin
                                export RELEASE=0
                                export IMAGE=\$DOCKER_TAG
                                DOCKER_DEFAULT_PLATFORM=linux/amd64,linux/arm64 ./e2e-tests/build
                                docker logout
                            "
                        sudo rm -rf ./build
                    '''
                }
                stash includes: 'results/docker/TAG', name: 'IMAGE'
                archiveArtifacts 'results/docker/TAG'
            }
        }
        stage('GoLicenseDetector test') {
            when {
                expression {
                    isPRJob && needToRunTests
                }
            }
            steps {
                sh """
                    mkdir -p $WORKSPACE/src/github.com/percona
                    ln -s $WORKSPACE $WORKSPACE/src/github.com/percona/percona-server-mongodb-operator
                    GO_IMAGE_TAG=\$(grep '^go ' $WORKSPACE/go.mod | cut -d' ' -f2 | cut -d. -f1,2)
                    sg docker -c "
                        docker run \
                            --rm \
                            -v $WORKSPACE/src/github.com/percona/percona-server-mongodb-operator:/go/src/github.com/percona/percona-server-mongodb-operator \
                            -w /go/src/github.com/percona/percona-server-mongodb-operator \
                            -e GOFLAGS='-buildvcs=false' \
                            golang:\${GO_IMAGE_TAG} sh -c '
                                go install github.com/google/go-licenses@v1.6.0;
                                /go/bin/go-licenses csv github.com/percona/percona-server-mongodb-operator/cmd/manager \
                                    | cut -d , -f 3 \
                                    | sort -u \
                                    > go-licenses-new || :
                            '
                    "
                    diff -u e2e-tests/license/compare/go-licenses go-licenses-new
                """
            }
        }
        stage('GoLicense test') {
            when {
                expression {
                    isPRJob && needToRunTests
                }
            }
            steps {
                sh '''
                    mkdir -p $WORKSPACE/src/github.com/percona
                    ln -s $WORKSPACE $WORKSPACE/src/github.com/percona/percona-server-mongodb-operator
                    GO_IMAGE_TAG=$(grep '^go ' $WORKSPACE/go.mod | cut -d' ' -f2 | cut -d. -f1,2)
                    sg docker -c "
                        docker run \
                            --rm \
                            -v $WORKSPACE/src/github.com/percona/percona-server-mongodb-operator:/go/src/github.com/percona/percona-server-mongodb-operator \
                            -w /go/src/github.com/percona/percona-server-mongodb-operator \
                            -e GOFLAGS='-buildvcs=false' \
                            golang:${GO_IMAGE_TAG} sh -c 'go build -v -o percona-server-mongodb-operator github.com/percona/percona-server-mongodb-operator/cmd/manager'
                    "
                '''

                withCredentials([string(credentialsId: 'GITHUB_API_TOKEN', variable: 'GITHUB_TOKEN')]) {
                    sh """
                        golicense -plain ./percona-server-mongodb-operator \
                            | grep -v 'license not found' \
                            | sed -r 's/^[^ ]+[ ]+//' \
                            | sort \
                            | uniq \
                            > golicense-new || true
                        diff -u e2e-tests/license/compare/golicense golicense-new
                    """
                }
            }
        }
        stage('Run tests for operator') {
            when {
                expression {
                    isPRJob && needToRunTests
                }
            }
            options {
                timeout(time: 7, unit: 'HOURS')
            }
            steps {
                script {
                    def branches = [:]
                    def clusters = neededClusterCount()
                    echo "Creating ${clusters} of up to ${clusterCount} clusters for ${countSkippedTests()} tests"
                    // Every cluster stage is declared in every build, so the stage view keeps the same
                    // columns; the clusters that are not needed show as skipped.
                    for (int i = 1; i <= clusterCount; i++) {
                        def cluster = "cluster${i}".toString()
                        def needed = i <= clusters
                        branches[cluster] = {
                            stage(cluster) {
                                if (needed) {
                                    clusterRunner(cluster)
                                } else {
                                    echo "Skipping ${cluster}: the tests left to run need ${clusters} clusters"
                                    org.jenkinsci.plugins.pipeline.modeldefinition.Utils.markStageSkippedForConditional(cluster)
                                }
                            }
                        }
                    }
                    parallel branches
                }
            }
        }
    }
    post {
        always {
            script {
                echo "CLUSTER ASSIGNMENTS\n" + tests.toString().replace("], ","]\n").replace("]]","]").replaceFirst("\\[","")

                if (needToRunTests && (currentBuild.result == null || currentBuild.result == 'SUCCESS')) {
                    failedEarlierOnPR = failedTestsOnPR()
                    if (failedEarlierOnPR) {
                        currentBuild.result = 'UNSTABLE'
                        currentBuild.description = "Failed earlier on this PR: ${failedEarlierOnPR.join(', ')}"
                        echo "Tests that failed earlier on this PR and have not passed since: ${failedEarlierOnPR.join(', ')}. The PR check stays failed until they pass."
                    } else if (tests && tests.every { it.result == 'passed' }) {
                        pushArtifactFile(e2ePassedMarker())
                    }
                }

                if (currentBuild.result != null && currentBuild.result != 'SUCCESS' && currentBuild.nextBuild == null && !waitingForTargetedRun) {
                    try {
                        slackSend channel: "@${AUTHOR_NAME}", color: '#FF0000', message: "[${JOB_NAME}]: build ${currentBuild.result}, ${BUILD_URL} owner: @${AUTHOR_NAME}"
                    }
                    catch (exc) {
                        slackSend channel: '#cloud-dev-ci', color: '#FF0000', message: "[${JOB_NAME}]: build ${currentBuild.result}, ${BUILD_URL} owner: @${AUTHOR_NAME}"
                    }
                }
                if (needToRunTests) {
                    if (isPRJob && currentBuild.nextBuild == null) {
                        def earlier = earlierRuns()
                        makeReport()
                        normalizeReports()

                        // pytest_html_merger needs at least one real pytest-html report. When every test
                        // was already passed in a previous build, only placeholders exist and it fails.
                        def hasHtmlReports = sh(returnStatus: true, script: "grep -qs 'Report generated on ' e2e-tests/reports/*.html") == 0

                        sh """
                            export PATH="\$HOME/.local/bin:\$PATH"
                            uv run junitparser merge --glob 'e2e-tests/reports/*.xml' ${reportXml}
                        """
                        junit testResults: reportXml, healthScaleFactor: 1.0
                        archiveArtifacts "${reportXml}"
                        writeClusterLoadEnvironment()
                        def allurePublished = publishAllureReport()

                        unstash 'IMAGE'
                        def IMAGE = sh(returnStdout: true, script: "cat results/docker/TAG").trim()
                        if (failedEarlierOnPR) {
                            TestsReport = "Failed earlier on this PR and not passed since: ${failedEarlierOnPR.join(', ')}. The PR check stays failed until they pass. To rerun them, comment:\r\n\r\n```\r\n/run ${failedEarlierOnPR.join(' ')}\r\n```\r\n\r\n" + TestsReport
                        }
                        if (isTargetedRun()) {
                            TestsReport = "Selected tests only, started by `/run` from @${env.GITHUB_COMMENT_AUTHOR}. Other tests did not run in this build.\r\n\r\n" + TestsReport
                        }
                        TestsReport = TestsReport + "\r\n\r\nCommit: ${env.CHANGE_URL}/commits/${env.GIT_COMMIT}\r\nImage: `${IMAGE}`\r\n"

                        if (hasHtmlReports) {
                            sh """
                                export PATH="\$HOME/.local/bin:\$PATH"
                                uv run pytest_html_merger -i e2e-tests/reports -o ${reportHtml} -t "PSMDB e2e tests - ${env.GIT_BRANCH} (${env.GIT_SHORT_COMMIT})"
                            """
                            formatReportDuration(reportHtml)
                            archiveArtifacts "${reportHtml}"
                            pushReportFile()

                            def reportUrl = "${testUrlPrefix}/${env.GIT_BRANCH}/${env.GIT_SHORT_COMMIT}/${reportHtml}"
                            currentBuild.description = "<a href=\"${reportUrl}\">Test report</a>"
                            TestsReport = TestsReport + "Test report: [report](${reportUrl})\r\n"
                            RunSummary += ", [report](${reportUrl})"
                        } else {
                            echo "No pytest-html reports in e2e-tests/reports, skipping the HTML report merge"
                        }
                        if (allurePublished) {
                            TestsReport = TestsReport + "Allure report: [allure](${env.BUILD_URL}allure/) (tests that ran and finished in this build only; see the table above for timeouts)\r\n"
                        }
                        TestsReport = reportMarker + "\r\n" + runLineMarker + RunSummary + " -->\r\n" + TestsReport + earlierRunsSection(earlier)
                        deleteJenkinsComments(false)
                        pullRequest.comment(TestsReport)
                    }
                    deleteOldClusters("$CLUSTER_NAME")
                    sh """
                        sudo docker system prune --volumes -af
                    """
                }
                deleteDir()
            }
        }
    }
}
