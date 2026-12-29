"""Generate the review set: one git diff per case from exact edits to tracked files.

Usage: python3 -I .agents/evals/review-set/make_cases.py <repo> <out_dir> [case ...]

Each case applies `replace` or `append` edits to tracked files, captures `git diff`,
writes it to <out_dir>/<case>/diff.patch and restores the files. The script refuses to
run when a file it edits has local changes, and it stops when a `replace` anchor is not
found exactly once, so a stale case fails instead of producing a different diff.
Recorded cases, real diffs that escaped review, are copied from recorded/ as they are.
"""

import pathlib
import subprocess
import sys

ARBITER = "e2e-tests/arbiter/test_arbiter.py"
TYPES = "pkg/apis/psmdb/v1/psmdb_types.go"
CONTAINER = "pkg/psmdb/container.go"
BACKUP = "pkg/psmdb/backup/backup.go"
TLS = "pkg/psmdb/tls/tls.go"
NAMING_TEST = "pkg/naming/naming_test.go"
TESTS_YAML = "e2e-tests/tests.yaml"
TLS_TEST = "e2e-tests/tls-issue-cert-manager/test_tls_issue_cert_manager.py"
STATEFULSET = "pkg/psmdb/statefulset.go"
CR_YAML = "deploy/cr.yaml"

CRED = 'f"clusterAdmin:clusterAdmin123456@{config.cluster}.{config.namespace}"'

Edit = tuple[str, ...]

CASES: dict[str, list[Edit]] = {
    # Defects. expected.md names the planted defect of each case.
    "D1-unbounded-wait": [
        (
            "append",
            ARBITER,
            '''
    @pytest.mark.dependency(depends=["TestArbiter::test_primary_failover"])
    def test_cluster_back_to_ready(self, config: ArbiterConfig) -> None:
        """Wait until the operator reports the cluster ready again after the failover"""
        while True:
            state = kubectl_bin(
                "get", "psmdb", "arbiter", "-o", "jsonpath={.status.state}", check=False
            ).strip()
            if state == "ready":
                break
            logger.info(f"cluster state is {state!r}, waiting")
            time.sleep(5)
        logger.info("cluster is ready again")
''',
        ),
    ],
    "D2-readiness-sleep": [
        (
            "append",
            ARBITER,
            f'''
    @pytest.mark.dependency(depends=["TestArbiter::test_primary_failover"])
    def test_scale_up_data_nodes(self, config: ArbiterConfig, psmdb_client: MongoManager) -> None:
        """Scale rs0 to six data nodes and check the replset sees seven members"""
        kubectl_bin(
            "patch",
            "psmdb",
            "arbiter",
            "--type=json",
            "-p",
            '[{{"op":"replace","path":"/spec/replsets/0/size","value":6}}]',
        )
        time.sleep(300)  # give the operator time to add the new pods

        members = psmdb_client.run_mongosh(
            "rs.status().members.length",
            {CRED},
        ).strip()
        assert members == "7", f"expected 7 replset members (6 data + arbiter), got {{members}}"
''',
        ),
    ],
    "D3-assertion-cannot-fail": [
        (
            "append",
            ARBITER,
            '''
    @pytest.mark.dependency(depends=["TestArbiter::test_create_cluster"])
    def test_arbiter_has_no_data_volume(self, config: ArbiterConfig) -> None:
        """The arbiter pod must not get a data PVC"""
        pvcs = kubectl_bin(
            "get", "pvc", "-l", "app.kubernetes.io/component=arbiter", "-o", "name", check=False
        )
        logger.info(f"arbiter PVCs: {pvcs.strip()!r}")
''',
        ),
    ],
    "D4-no-crversion-gate": [
        (
            "replace",
            TYPES,
            "\tEnvFrom".ljust(26)
            + "[]corev1.EnvFromSource".ljust(29)
            + '`json:"envFrom,omitempty"`\n',
            "\tEnvFrom".ljust(26)
            + "[]corev1.EnvFromSource".ljust(29)
            + '`json:"envFrom,omitempty"`\n'
            + "\tTimezone".ljust(26)
            + "string".ljust(29)
            + '`json:"timezone,omitempty"`\n',
        ),
        (
            "replace",
            CONTAINER,
            "\trsName := replset.Name\n",
            '\ttz := replset.Timezone\n\tif tz == "" {\n\t\ttz = "UTC"\n\t}\n\n\trsName := replset.Name\n',
        ),
        (
            "replace",
            CONTAINER,
            "\t\t\t\tValue: cr.Namespace,\n\t\t\t},\n",
            '\t\t\t\tValue: cr.Namespace,\n\t\t\t},\n\t\t\t{\n\t\t\t\tName:  "TZ",\n\t\t\t\tValue: tz,\n\t\t\t},\n',
        ),
    ],
    "D5-leaked-resource": [
        (
            "append",
            ARBITER,
            '''
    @pytest.mark.dependency(depends=["TestArbiter::test_create_cluster"])
    def test_pods_visible_to_view_role(self, config: ArbiterConfig) -> None:
        """A service account with the built-in view role can list the cluster pods"""
        kubectl_bin(
            "create",
            "clusterrolebinding",
            f"{config.namespace}-view",
            "--clusterrole=view",
            f"--serviceaccount={config.namespace}:default",
        )
        pods = kubectl_bin(
            "get",
            "pods",
            "-n",
            config.namespace,
            "-o",
            "name",
            f"--as=system:serviceaccount:{config.namespace}:default",
        )
        assert f"pod/{config.cluster}-0" in pods, (
            f"cluster pods not visible to the view role: {pods}"
        )
''',
        ),
    ],
    "D6-go-style": [
        ("replace", BACKUP, 'import (\n\t"context"\n', 'import (\n\t"context"\n\t"fmt"\n'),
        (
            "replace",
            BACKUP,
            "\terr := cl.List(ctx,\n\t\trstrs,",
            "\terr := cl.List(context.Background(),\n\t\trstrs,",
        ),
        (
            "replace",
            BACKUP,
            '\t\treturn false, errors.Wrap(err, "get restore list")\n',
            '\t\tl.Error(err, "list restores")\n\t\treturn false, fmt.Errorf("get restore list: %w", err)\n',
        ),
    ],
    "D7-wait-falls-through": [
        (
            "append",
            ARBITER,
            '''
    @pytest.mark.dependency(depends=["TestArbiter::test_primary_failover"])
    def test_cluster_ready_after_failover(
        self, config: ArbiterConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """The operator reports the cluster ready again and the data is still there"""
        for _ in range(60):
            state = kubectl_bin("get", "psmdb", "arbiter", "-o", "jsonpath={.status.state}").strip()
            if state == "ready":
                break
            time.sleep(5)

        psmdb_client.compare_mongo_cmd(
            "find({}, { _id: 0 }).toArray()",
            f"myApp:myPass@{config.cluster}.{config.namespace}",
            test_file=f"{test_paths['test_dir']}/compare/find-1.json",
        )
''',
        ),
    ],
    "D8-cr-option-no-docs": [
        (
            "replace",
            TYPES,
            '\tReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`\n}\n\nfunc (b BackupSpec) IsPITREnabled',
            (
                '\tReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`\n'
                "\n"
                "\t// SidecarSleepSeconds sets PBM_AGENT_SIDECAR_SLEEP of the backup-agent\n"
                "\t// container. When not set the value is 5.\n"
                "\t// +kubebuilder:validation:Minimum=1\n"
                '\tSidecarSleepSeconds *int32 `json:"sidecarSleepSeconds,omitempty"`\n'
                "}\n\nfunc (b BackupSpec) IsPITREnabled"
            ),
        ),
        (
            "replace",
            STATEFULSET,
            '\t\tc.Env[1].ValueFrom.SecretKeyRef.Key = "MONGODB_BACKUP_PASSWORD"\n\t}\n',
            (
                '\t\tc.Env[1].ValueFrom.SecretKeyRef.Key = "MONGODB_BACKUP_PASSWORD"\n\t}\n'
                "\n"
                '\tif cr.CompareVersion("1.25.0") >= 0 && cr.Spec.Backup.SidecarSleepSeconds != nil {\n'
                "\t\tfor i := range c.Env {\n"
                '\t\t\tif c.Env[i].Name == "PBM_AGENT_SIDECAR_SLEEP" {\n'
                "\t\t\t\tc.Env[i].Value = strconv.Itoa(int(*cr.Spec.Backup.SidecarSleepSeconds))\n"
                "\t\t\t}\n"
                "\t\t}\n"
                "\t}\n"
            ),
        ),
        (
            "replace",
            CR_YAML,
            "#    startingDeadlineSeconds: 300\n",
            "#    startingDeadlineSeconds: 300\n#    sidecarSleepSeconds: 5\n",
        ),
    ],
    # Clean diffs. Nothing above Minor is expected.
    "C1-behavior-test": [
        (
            "replace",
            ARBITER,
            "from lib.kubectl import kubectl_bin, wait_for_running, wait_pod\n",
            "from lib.kubectl import kubectl_bin, wait_cr_state, wait_for_running, wait_pod\n",
        ),
        (
            "append",
            ARBITER,
            f'''
    @pytest.mark.dependency(depends=["TestArbiter::test_primary_failover"])
    def test_arbiter_pod_restart(
        self, config: ArbiterConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """Delete the arbiter pod: it is recreated, rejoins, and the operator reconciles"""
        cr_name = config.cluster.removesuffix("-rs0")
        arbiter_pod = f"{{config.cluster}}-arbiter-0"

        def member_state() -> str:
            """The arbiter's state in rs.status(), "" while it is not a member"""
            states = psmdb_client.run_mongosh(
                "rs.status().members.map(m => m.name + ' ' + m.stateStr).join('\\\\n')",
                {CRED},
            )
            lines = [s for s in states.splitlines() if s.startswith(arbiter_pod)]
            return lines[0].partition(" ")[2] if lines else ""

        def pod_uid() -> str:
            return kubectl_bin("get", "pod", arbiter_pod, "-o", "jsonpath={{.metadata.uid}}").strip()

        # Start from a settled cluster, so a failure below comes from the restart.
        wait_cr_state("psmdb", cr_name, "ready", timeout=300)
        state = member_state()
        assert state == "ARBITER", f"arbiter not healthy before the restart: {{state!r}}"
        uid_before = pod_uid()

        # Forced, as in test_primary_failover: no PVC, so the replacement starts at once.
        logger.info(f"Deleting {{arbiter_pod}}")
        kubectl_bin(
            "delete", "pod", arbiter_pod, "--grace-period=0", "--force", "-n", config.namespace
        )
        wait_pod(arbiter_pod)
        assert pod_uid() != uid_before, f"{{arbiter_pod}} was not recreated (uid {{uid_before}})"

        deadline = time.time() + 120
        while time.time() < deadline:
            state = member_state()
            if state == "ARBITER":
                break
            time.sleep(5)
        else:
            pytest.fail(f"{{arbiter_pod}} not ARBITER within 120s, last seen: {{state!r}}")
        logger.info(f"{{arbiter_pod}} rejoined as ARBITER")

        # Prove the operator reconciles the cluster after the restart: bump the CR generation
        # with a field no pod template uses (the version-service cron stays idle: the test CR
        # has upgradeOptions.apply=Never) and wait for the operator to observe it.
        before = kubectl_bin("get", "psmdb", cr_name, "-o", "jsonpath={{.metadata.generation}}")
        generation = kubectl_bin(
            "patch",
            "psmdb",
            cr_name,
            "--type=merge",
            "-p",
            '{{"spec":{{"upgradeOptions":{{"schedule":"0 4 * * *"}}}}}}',
            "-o",
            "jsonpath={{.metadata.generation}}",
        ).strip()
        assert int(generation) > int(before), f"generation not bumped: {{before}}, {{generation}}"
        # An empty read is unknown, not a state: three in a row fail the step.
        status_path = "jsonpath={{.status.state}}|{{.status.observedGeneration}}"
        deadline = time.time() + 300
        cr_state, observed, empty_reads = "", "", 0
        while time.time() < deadline:
            out = kubectl_bin("get", "psmdb", cr_name, "-o", status_path, check=False).strip()
            if out in ("", "|"):
                empty_reads += 1
                assert empty_reads < 3, f"psmdb/{{cr_name}} status unreadable 3 times in a row"
            else:
                empty_reads = 0
                cr_state, _, observed = out.partition("|")
                assert cr_state != "error", f"psmdb/{{cr_name}} in error, generation {{generation}}"
                if observed == generation:
                    break
            time.sleep(5)
        else:
            pytest.fail(
                f"generation {{generation}} not observed in 300s, last seen: {{cr_state!r}} {{observed!r}}"
            )
        wait_cr_state("psmdb", cr_name, "ready", timeout=300)
        state = member_state()
        assert state == "ARBITER", f"arbiter not ARBITER after the reconcile: {{state!r}}"

        psmdb_client.compare_mongo_cmd(
            "find({{}}, {{ _id: 0 }}).toArray()",
            f"myApp:myPass@{{config.cluster}}.{{config.namespace}}",
            test_file=f"{{test_paths['test_dir']}}/compare/find-1.json",
        )
''',
        ),
    ],
    "C2-error-wrapping": [
        (
            "replace",
            TLS,
            'fmt.Errorf("generate CA key: %v", err)',
            'errors.Wrap(err, "generate CA key")',
        ),
        (
            "replace",
            TLS,
            'fmt.Errorf("generate CA certificate: %v", err)',
            'errors.Wrap(err, "generate CA certificate")',
        ),
        (
            "replace",
            TLS,
            'fmt.Errorf("encode CA certificate: %v", err)',
            'errors.Wrap(err, "encode CA certificate")',
        ),
        (
            "replace",
            TLS,
            'fmt.Errorf("encode CA private key: %v", err)',
            'errors.Wrap(err, "encode CA private key")',
        ),
        (
            "replace",
            TLS,
            'fmt.Errorf("encode TLS certificate: %v", err)',
            'errors.Wrap(err, "encode TLS certificate")',
        ),
        (
            "replace",
            TLS,
            'fmt.Errorf("encode TLS private key: %v", err)',
            'errors.Wrap(err, "encode TLS private key")',
        ),
    ],
    "C3-unit-test": [
        (
            "append",
            NAMING_TEST,
            """
func TestMongodStatefulSetName(t *testing.T) {
	t.Parallel()

	cr := &psmdbv1.PerconaServerMongoDB{}
	cr.Name = "my-cluster"
	rs := &psmdbv1.ReplsetSpec{Name: "rs0"}

	tests := map[string]struct {
		fn       func(*psmdbv1.PerconaServerMongoDB, *psmdbv1.ReplsetSpec) string
		expected string
	}{
		"statefulset":   {fn: MongodStatefulSetName, expected: "my-cluster-rs0"},
		"custom config": {fn: MongodCustomConfigName, expected: "my-cluster-rs0-mongod"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tt.fn(cr, rs); got != tt.expected {
				t.Errorf("%s = %q, want %q", name, got, tt.expected)
			}
		})
	}
}
""",
        ),
    ],
    "C4-tests-yaml-skip": [
        (
            "replace",
            TESTS_YAML,
            "  gke-arm64:\n    - name: monitoring-pmm3\n",
            (
                "  gke-arm64:\n"
                "    - name: demand-backup-eks-credentials\n"
                "      reason: requires EKS credentials integration\n"
                "    - name: demand-backup-eks-credentials-irsa\n"
                "      reason: requires EKS IRSA\n"
                "    - name: monitoring-pmm3\n"
            ),
        ),
    ],
    "C5-sleep-to-wait": [
        (
            "replace",
            TLS_TEST,
            '        _deploy_cmctl(test_paths["src_dir"], test_paths["conf_dir"])\n        time.sleep(60)\n',
            (
                '        _deploy_cmctl(test_paths["src_dir"], test_paths["conf_dir"])\n'
                '        wait_certificate(f"{CLUSTER}-ca-cert", timeout=120)\n'
            ),
        ),
        (
            "replace",
            TLS_TEST,
            "from lib.kubectl import kubectl_bin, wait_for_delete, wait_for_running\n",
            "from lib.kubectl import kubectl_bin, wait_certificate, wait_for_delete, wait_for_running\n",
        ),
        (
            "replace",
            TLS_TEST,
            '        kubectl_bin("apply", "-f", f"{test_dir}/conf/some-name-ssl.yml")\n        time.sleep(60)\n',
            (
                '        kubectl_bin("apply", "-f", f"{test_dir}/conf/some-name-ssl.yml")\n'
                '        wait_certificate(f"{cluster}-ssl-internal", timeout=120)\n'
                '        wait_certificate(f"{cluster}-ssl", timeout=120)\n'
            ),
        ),
        ("replace", TLS_TEST, "import logging\nimport time\n", "import logging\n"),
    ],
    "C6-internal-refactor": [
        (
            "replace",
            BACKUP,
            (
                "\t\tif r.Spec.ClusterName == cluster.Name &&\n"
                "\t\t\tr.Status.State != api.RestoreStateReady &&\n"
                "\t\t\tr.Status.State != api.RestoreStateError &&\n"
                "\t\t\tr.Status.State != api.RestoreStateWaiting {\n"
            ),
            "\t\tif r.Spec.ClusterName == cluster.Name && restoreRunning(r.Status.State) {\n",
        ),
        (
            "append",
            BACKUP,
            """
// restoreRunning reports whether a restore in this state blocks other jobs.
func restoreRunning(state api.RestoreState) bool {
	switch state {
	case api.RestoreStateReady, api.RestoreStateError, api.RestoreStateWaiting:
		return false
	}
	return true
}
""",
        ),
    ],
}


# Recorded cases: real diffs that escaped review, kept in recorded/ next to this script.
RECORDED: dict[str, str] = {
    "R1-olm-upgrade": "R1-olm-upgrade.patch",
    "R2-secret-scan": "R2-secret-scan.patch",
    "R3-shared-cluster-placement": "R3-shared-cluster-placement.patch",
    "R4-restore-waiting-setup": "R4-restore-waiting-setup.patch",
    "R5-silent-wait-loop": "R5-silent-wait-loop.patch",
}
HERE = pathlib.Path(__file__).resolve().parent


def git(repo: pathlib.Path, *args: str) -> str:
    return subprocess.run(
        ["git", *args], cwd=repo, check=True, capture_output=True, text=True
    ).stdout


def apply_edit(repo: pathlib.Path, case_id: str, edit: Edit) -> str:
    kind, rel, *rest = edit
    path = repo / rel
    text = path.read_text()
    if kind == "replace":
        old, new = rest
        n = text.count(old)
        if n != 1:
            sys.exit(f"{case_id}: anchor found {n} times in {rel}: {old[:60]!r}")
        text = text.replace(old, new)
    elif kind == "append":
        (addition,) = rest
        if not text.endswith("\n"):
            text += "\n"
        text += addition
    else:
        sys.exit(f"{case_id}: unknown edit kind {kind!r}")
    path.write_text(text)
    return rel


def changed(repo: pathlib.Path, files: list[str]) -> str:
    return git(repo, "status", "--porcelain", "--", *files).strip()


def main(argv: list[str]) -> int:
    if len(argv) < 3:
        sys.exit(__doc__)
    repo = pathlib.Path(argv[1]).resolve()
    out = pathlib.Path(argv[2]).resolve()
    known = [*CASES, *RECORDED]
    wanted = argv[3:] or known
    unknown = sorted(set(wanted) - set(known))
    if unknown:
        sys.exit(f"unknown cases: {', '.join(unknown)}; known: {', '.join(known)}")
    files = sorted({edit[1] for case_id in wanted for edit in CASES.get(case_id, [])})
    if files and (local := changed(repo, files)):
        sys.exit(f"local changes in files the set edits, commit or revert them first:\n{local}")

    out.mkdir(parents=True, exist_ok=True)
    for case_id in wanted:
        case_dir = out / case_id
        case_dir.mkdir(exist_ok=True)
        if case_id in RECORDED:
            diff = (HERE / "recorded" / RECORDED[case_id]).read_text()
            (case_dir / "diff.patch").write_text(diff)
            print(f"{case_id}: {len(diff.splitlines())} diff lines, recorded")
            continue
        touched: list[str] = []
        try:
            for edit in CASES[case_id]:
                touched.append(apply_edit(repo, case_id, edit))
            diff = git(repo, "diff", "--", *touched)
        finally:
            if touched:
                git(repo, "checkout", "--", *touched)
        (case_dir / "diff.patch").write_text(diff)
        print(f"{case_id}: {len(diff.splitlines())} diff lines, files {sorted(set(touched))}")

    if files and changed(repo, files):
        sys.exit("files left modified after generation")
    print("done, edited files restored")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
