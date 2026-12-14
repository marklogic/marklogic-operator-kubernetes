// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
// Run from the repository root with Groovy 3. No Jenkins, AWS or cluster access.
def source = new File('Jenkinsfile').text.replaceAll(/(?m)^@(Library|NonCPS).*$/, '')
def calls = []
def locked = false
def failAt = ''
def failures = 0
def pythonChecked = false
def inventoryBuilt = false
def messages = []
def steps = new Binding([
    params: [EKS_MARKLOGIC_IMAGE_TAG:'latest-12', VERIFY_ISTIO_AMBIENT:true],
    env: [BUILD_NUMBER:'42'],
    error: { throw new IllegalArgumentException(it) },
    echo: { msg -> messages << msg.toString() },
    pwd: { opts -> '/tmp/agent' },
    lock: { opts, body ->
        assert pythonChecked && inventoryBuilt
        pythonChecked = false
        inventoryBuilt = false
        assert opts.resource == 'jenkinsKubeNinjasEksCluster'
        if (failAt == 'queue') { throw new IllegalStateException('queue') }
        locked = true
        try { body() } finally { locked = false }
    },
    withEnv: { settings, body ->
        assert settings*.toString().contains('EKS_OPERATOR_TAG=ci-abc123-42')
        body()
    },
    withCredentials: { bindings, body -> assert locked; body() },
    timeout: { opts, body -> assert opts.time > 0; body() },
    stage: { name, body -> assert locked; body() },
    catchError: { opts, body ->
        assert opts.buildResult == 'FAILURE' && !opts.catchInterruptions
        try { body() } catch (IllegalStateException ex) { failures++ }
    },
    sh: { arg ->
        if (arg instanceof Map) { return arg.script.startsWith('git') ? 'abc123' : '123456789012' }
        def cmd = arg.toString().trim()
        if (cmd == 'python3 -B -m unittest discover -s test/eks-config') {
            assert !locked
            if (failAt == 'python') { throw new IllegalStateException('python') }
            pythonChecked = true
            return
        }
        if (cmd == 'make -B eks-test-inventory') {
            assert pythonChecked && !locked && !inventoryBuilt
            if (failAt == 'inventory') { throw new IllegalStateException('inventory') }
            inventoryBuilt = true
            return
        }
        if (cmd.contains('go install')) { return }
        assert locked
        def target = (cmd =~ /make (e2e-[a-z-]+)/)[0][1]
        calls << target
        if (target.startsWith('e2e-test-')) {
            def suite = target == 'e2e-test-eks' ? 'cluster' : target - 'e2e-test-eks-'
            assert cmd.contains("--junitfile test/test_results/e2e-eks-${suite}.xml")
            assert cmd.contains("check_report.py run --suite ${suite} --junitfile test/test_results/e2e-eks-${suite}.xml --")
            assert cmd.contains('E2E_TOP_LEVEL_PARALLELISM=4')
            assert cmd.contains('amazonaws.com/jenkins-kube-ninjas/marklogic-server-ubi-rootless:latest-12')
        }
        if (target == 'e2e-setup-eks' && failAt == 'interrupted') {
            throw new InterruptedException('setup interrupted')
        }
        if (target == 'e2e-cleanup-eks' && failAt == 'cleanup-interrupted') {
            throw new InterruptedException('cleanup interrupted')
        }
        if (target == failAt || (target == 'e2e-cleanup-eks' && failAt in ['double', 'interrupted']) ||
                (target == 'e2e-setup-eks' && failAt in ['double', 'cleanup-interrupted'])) {
            throw new IllegalStateException(target)
        }
        if (failAt == 'failed-dirty' && target == 'e2e-test-eks') {
            throw new IllegalStateException('cluster')
        }
        if (failAt in ['dirty', 'failed-dirty'] && target == 'e2e-verify-eks-clean' && calls.count(target) == 2) {
            throw new IllegalStateException('dirty')
        }
    }
])
def job = new GroovyShell(steps).parse(source)
assert job.goTestOverride('unit.xml') == "GO_TEST='python3 -B test/eks-config/check_report.py run --junitfile unit.xml --'"
['minikube', 'eks'].each { runtime ->
    def commands = []
    def unitJob = new GroovyShell(new Binding([
        params: [E2E_RUNTIME: runtime],
        sh: { command -> commands << command.toString() }
    ])).parse(source)
    unitJob.runTests()
    assert commands.any { it.contains('unittest discover') } == (runtime == 'minikube')
    assert commands.any { it.contains("make test-upgrade-runner " + job.goTestOverride('test/test_results/upgrade-runner.xml')) }
}
new File('Makefile').eachLine { line ->
    if (line.contains('$(GO_TEST)')) {
        assert !(line =~ /\$\(GO_TEST\)( -tags upgradee2e)? -v\b/)
    }
}
def plans = [
    ['fresh','cluster',['cluster']],
    ['fresh','namespace-only',['namespace']],
    ['fresh','both',['cluster','namespace']],
    ['upgrade','cluster',['upgrade-cluster']],
    ['upgrade','namespace-only',['upgrade-namespace']],
    ['upgrade','both',['upgrade-cluster','upgrade-namespace']]
]
plans.each { mode, scope, suites ->
    assert job.eksTestPlan(mode, scope, false, false) == suites
}
assert job.eksTestPlan('fresh','both',true,true) == ['cluster','istio','vac','namespace','namespace-vac']
assert job.eksTestPlan('fresh','namespace-only',true,true) == ['namespace','namespace-vac']
assert job.eksTestPlan('upgrade','both',true,false) == ['upgrade-cluster','upgrade-namespace']
[['upgrade','both',false,true],['fresh','dynamic-drain',false,false]].each { inputs ->
    try { job.eksTestPlan(*inputs); assert false } catch (IllegalArgumentException expected) {}
}
def run = { failure ->
    calls.clear()
    messages.clear()
    failAt = failure
    job.runEKSPlan(['upgrade-cluster','upgrade-namespace'], '4')
}
['double', 'interrupted'].each { failure ->
    try { run(failure); assert false } catch (Exception ex) {
        if (failure == 'interrupted') {
            assert ex instanceof InterruptedException && ex.message == 'setup interrupted'
        } else {
            assert ex instanceof IllegalStateException && ex.message == 'e2e-setup-eks'
        }
    }
    assert calls == ['e2e-preflight-eks', 'e2e-setup-eks', 'e2e-cleanup-eks']
    assert !locked && messages.count { it.contains('EKS cleanup also failed: e2e-cleanup-eks') } == 1
}
try { run('cleanup-interrupted'); assert false } catch (InterruptedException ex) {
    assert ex.message == 'cleanup interrupted'
}
assert !locked && messages.any { it.contains('e2e-setup-eks') }
run('')
assert calls == ['e2e-preflight-eks','e2e-setup-eks','e2e-verify-eks-clean','e2e-test-eks-upgrade-cluster',
                 'e2e-verify-eks-clean','e2e-test-eks-upgrade-namespace','e2e-verify-eks-clean','e2e-cleanup-eks']
run('e2e-test-eks-upgrade-cluster')
assert failures == 1 && calls.contains('e2e-test-eks-upgrade-namespace')
['python','inventory','queue','e2e-preflight-eks','dirty','e2e-setup-eks','e2e-verify-eks-clean','e2e-cleanup-eks'].each { failure ->
    try { run(failure); assert false } catch (IllegalStateException ex) { assert ex.message == failure }
    assert !locked
    if (failure in ['python', 'inventory', 'queue']) { assert calls.empty }
    else if (failure == 'e2e-preflight-eks') { assert calls == [failure] }
    else { assert calls.last() == 'e2e-cleanup-eks' }
    if (failure == 'dirty') { assert !calls.contains('e2e-test-eks-upgrade-namespace') }
    if (failure == 'e2e-verify-eks-clean') { assert !calls.any { it.startsWith('e2e-test-') } }
}
// A failed cluster suite followed by incomplete teardown must not hand off to Istio.
calls.clear()
failAt = 'failed-dirty'
try { job.runEKSPlan(['cluster','istio'], '4'); assert false } catch (IllegalStateException ex) {
    assert ex.message == 'dirty'
}
assert !locked && failures == 2
assert calls == ['e2e-preflight-eks','e2e-setup-eks-istio','e2e-verify-eks-clean',
                 'e2e-test-eks','e2e-verify-eks-clean','e2e-cleanup-eks']
calls.clear()
failAt = ''
job.runEKSPlan(job.eksTestPlan('fresh', 'both', true, true), '4')
assert calls.take(2) == ['e2e-preflight-eks', 'e2e-setup-eks-istio']
assert calls.findAll { it.startsWith('e2e-test-') } ==
       ['e2e-test-eks', 'e2e-test-eks-istio', 'e2e-test-eks-vac', 'e2e-test-eks-namespace', 'e2e-test-eks-namespace-vac']
assert calls.last() == 'e2e-cleanup-eks'
println 'EKS plans, reporting, lock and failure handling passed'
