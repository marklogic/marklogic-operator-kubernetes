// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

/* groovylint-disable CompileStatic, LineLength, VariableTypeRequired */
// This Jenkinsfile defines internal MarkLogic build pipeline.

//Shared library definitions: https://github.com/marklogic/MarkLogic-Build-Libs/tree/1.0-declarative/vars
@Library('shared-libraries@1.0-declarative')
import groovy.json.JsonSlurperClassic

emailList = 'vitaly.korolev@progress.com, sumanth.ravipati@progress.com, peng.zhou@progress.com, barkha.choithani@progress.com, romain.winieski@progress.com'
emailSecList = 'Mahalakshmi.Srinivasan@progress.com'
gitCredID = 'marklogic-builder-github'
operatorRegistry = 'ml-marklogic-operator-dev.bed-artifactory.bedford.progress.com'
JIRA_ID = ''
JIRA_ID_PATTERN = /(?i)(MLE)-\d{3,6}/
operatorRepo = 'marklogic-kubernetes-operator'
timeStamp = new Date().format('yyyyMMdd')
branchNameTag = env.BRANCH_NAME.replaceAll('/', '-')

// Define local funtions
String resolveTopLevelParallelism() {
    def topLevelParallelism = params.E2E_TOP_LEVEL_PARALLELISM?.trim() ?: (params.E2E_RUNTIME == 'eks' ? '4' : '1')
    if (!(topLevelParallelism ==~ /[1-4]/)) {
        error "E2E_TOP_LEVEL_PARALLELISM must be an integer from 1 to 4 (got: '${params.E2E_TOP_LEVEL_PARALLELISM}')."
    }
    return topLevelParallelism
}

void preBuildCheck() {
    sh '''
        rm -rf test/test_results
        mkdir -p test/test_results
    '''

    // Initialize parameters as env variables as workaround for https://issues.jenkins-ci.org/browse/JENKINS-41929
    evaluate """${ def script = ''; params.each { k, v -> script += "env.${k } = '''${v}'''\n" }; return script}"""
    env.E2E_TOP_LEVEL_PARALLELISM = resolveTopLevelParallelism()

    JIRA_ID = extractJiraID()
    echo 'Jira ticket number: ' + JIRA_ID

    if (env.GIT_URL) {
        githubAPIUrl = GIT_URL.replace('.git', '').replace('github.com', 'api.github.com/repos')
        echo 'githubAPIUrl: ' + githubAPIUrl
    } else {
        echo 'Warning: GIT_URL is not defined'
    }

    if (env.CHANGE_ID) {
        if (prDraftCheck()) { sh 'exit 1' }
        if (getReviewState().equalsIgnoreCase('CHANGES_REQUESTED')) {
            echo 'PR changes requested. (' + reviewState + ') Aborting.'
            sh 'exit 1'
        }
    }

    // our VMs sometimes disable bridge traffic. this should help to restore it.
    sh 'sudo modprobe br_netfilter'
    sh 'sudo sh -c "echo 1 > /proc/sys/net/bridge/bridge-nf-call-iptables"'
}

@NonCPS
def extractJiraID() {
    // Extract Jira ID from one of the environment variables
    def match
    if (env.CHANGE_TITLE) {
        match = env.CHANGE_TITLE =~ JIRA_ID_PATTERN
    }
    else if (env.BRANCH_NAME) {
        match = env.BRANCH_NAME =~ JIRA_ID_PATTERN
    }
    else if (env.GIT_BRANCH) {
        match = env.GIT_BRANCH =~ JIRA_ID_PATTERN
    }
    else {
        echo 'Warning: No Git title or branch available.'
        return ''
    }
    try {
        return match[0][0]
    } catch (any) {
        echo 'Warning: Jira ticket number not detected.'
        return ''
    }
}

def prDraftCheck() {
    withCredentials([usernameColonPassword(credentialsId: gitCredID, variable: 'Credentials')]) {
        PrObj = sh(returnStdout: true, script:'''
                    curl -s -u $Credentials  -X GET  ''' + githubAPIUrl + '''/pulls/$CHANGE_ID
                    ''')
    }
    def jsonObj = new JsonSlurperClassic().parseText(PrObj.toString().trim())
    return jsonObj.draft
}

def getReviewState() {
    def reviewResponse
    def commitHash
    withCredentials([usernameColonPassword(credentialsId: gitCredID, variable: 'Credentials')]) {
        reviewResponse = sh(returnStdout: true, script:'''
                            curl -s -u $Credentials  -X GET  ''' + githubAPIUrl + '''/pulls/$CHANGE_ID/reviews
                            ''')
        commitHash = sh(returnStdout: true, script:'''
                        curl -s -u $Credentials  -X GET  ''' + githubAPIUrl + '''/pulls/$CHANGE_ID
                        ''')
    }
    def jsonObj = new JsonSlurperClassic().parseText(commitHash.toString().trim())
    def commitId = jsonObj.head.sha
    println(commitId)
    def reviewState = getReviewStateOfPR reviewResponse, 2, commitId
    echo reviewState
    return reviewState
}

String htmlEscape(value) {
    value.toString()
        .replace('&', '&amp;')
        .replace('<', '&lt;')
        .replace('>', '&gt;')
        .replace('"', '&quot;')
        .replace("'", '&#39;')
}

String githubRepositoryUrl() {
    if (!env.GIT_URL) {
        return ''
    }
    return env.GIT_URL
        .replaceFirst('^git@github\\.com:', 'https://github.com/')
        .replaceFirst('^https?://github\\.com/', 'https://github.com/')
        .replaceFirst('\\.git$', '')
}

Map junitSummary() {
    def output = sh(returnStdout: true, script: '''
        if ! command -v python3 >/dev/null 2>&1; then
            echo unavailable
            exit 0
        fi
        python3 - <<'PY' || echo unavailable
import glob
import xml.etree.ElementTree as ET

total = failed = skipped = 0
failures = []
reports = 0
for path in glob.glob('test/test_results/*.xml'):
    try:
        root = ET.parse(path).getroot()
    except ET.ParseError:
        print('unavailable')
        raise SystemExit
    reports += 1
    for case in root.iter('testcase'):
        total += 1
        if case.find('skipped') is not None:
            skipped += 1
        if case.find('failure') is not None or case.find('error') is not None:
            failed += 1
            name = case.attrib.get('name', 'unnamed test')
            classname = case.attrib.get('classname', '')
            failures.append(f'{classname}.{name}' if classname else name)

if not reports:
    print('unavailable')
else:
    print(f'available\t{total}\t{failed}\t{skipped}')
for failure in failures[:5]:
    print(failure.replace('\\t', ' ').replace('\\n', ' '))
PY
    ''').trim()

    def lines = output ? output.readLines() : []
    def counts = lines ? lines[0].split('\\t') : []
    def available = counts.size() == 4 && counts[0] == 'available'
    def total = available ? counts[1].toInteger() : 0
    def failed = available ? counts[2].toInteger() : 0
    def skipped = available ? counts[3].toInteger() : 0
    [available: available, total: total, failed: failed, skipped: skipped, failures: available && lines.size() > 1 ? lines[1..-1] : []]
}

void resultNotification(status) {
    def author, authorEmail, emailList
    //add author of a PR to email list if available
    if (env.CHANGE_AUTHOR) {
        author = env.CHANGE_AUTHOR.toString().trim().toLowerCase()
        authorEmail = getEmailFromGITUser author
        emailList = params.emailList + ',' + authorEmail
    } else {
        emailList = params.emailList
    }
    def jiraLink = "https://progresssoftware.atlassian.net/browse/${JIRA_ID}"
    def testSummary = junitSummary()
    def passed = testSummary.total - testSummary.failed - testSummary.skipped
    def testResultSummary = testSummary.available ? "${testSummary.total} total | ${passed} passed | ${testSummary.failed} failed | ${testSummary.skipped} skipped" : 'JUnit results unavailable'
    def branch = env.CHANGE_BRANCH ?: env.BRANCH_NAME ?: 'N/A'
    def pullRequest = env.CHANGE_ID ? "#${env.CHANGE_ID}" : 'N/A'
    def repositoryUrl = githubRepositoryUrl()
    def branchValue = repositoryUrl && branch != 'N/A' ? "<a href='${htmlEscape("${repositoryUrl}/tree/${branch}")}'>${htmlEscape(branch)}</a>" : htmlEscape(branch)
    def pullRequestUrl = env.CHANGE_URL ?: (repositoryUrl && env.CHANGE_ID ? "${repositoryUrl}/pull/${env.CHANGE_ID}" : '')
    def pullRequestValue = pullRequestUrl ? "<a href='${htmlEscape(pullRequestUrl)}'>${htmlEscape(pullRequest)}</a>" : htmlEscape(pullRequest)
    def jiraValue = JIRA_ID ? "<a href='${htmlEscape(jiraLink)}'>${htmlEscape(JIRA_ID)}</a>" : 'N/A'
    def commit = env.GIT_COMMIT ? env.GIT_COMMIT.take(7) : 'N/A'
    def trigger = env.BUILD_USER ?: env.CHANGE_AUTHOR ?: 'N/A'
    def testPlan = "${params.E2E_RUNTIME}, ${params.E2E_SCOPE}, ${params.E2E_INSTALL_MODE}, Istio ${params.VERIFY_ISTIO_AMBIENT ? 'enabled' : 'disabled'}, parallelism ${env.E2E_TOP_LEVEL_PARALLELISM}"
    def statusColor = status.contains('Success') ? '#067647' : status.contains('Unstable') ? '#b54708' : '#b42318'
    def failedTestItems = testSummary.failures.collect { failure -> "<li>${htmlEscape(failure)}</li>" }.join('')
    if (testSummary.failed > testSummary.failures.size()) {
        failedTestItems += "<li>+${testSummary.failed - testSummary.failures.size()} more; see the Test Report.</li>"
    }
    def failedTests = failedTestItems ? "<h3>Failed Tests</h3><ul>${failedTestItems}</ul>" : ''
    def failedStage = env.FAILED_STAGE ?: 'Not recorded; see build log'
    def failedStageRow = (status.contains('Failure') || status.contains('Unstable')) ? "<tr><th align='left'>Failed Stage</th><td colspan='3'>${htmlEscape(failedStage)}</td></tr>" : ''
    def duration = currentBuild.durationString.replaceFirst(/\s+and counting$/, '').trim()
    def emailBody = """
        <table cellpadding='7' cellspacing='0' style='border-collapse:collapse;border:1px solid #d0d5dd'>
         <tr><th align='left'>Status</th><td style='color:${statusColor}' colspan='3'>${htmlEscape(status)} | ${duration}</td></tr>
         <tr><th align='left'>Branch | PR</th><td>${branchValue} | ${pullRequestValue}</td><th align='left'>Commit</th><td>${htmlEscape(commit)}</td></tr>
          <tr><th align='left'>Triggered by</th><td>${htmlEscape(trigger)}</td><th align='left'>Jira</th><td>${jiraValue}</td></tr>
          ${failedStageRow}
          <tr><th align='left'>Test Plan</th><td colspan='3'>${htmlEscape(testPlan)}</td></tr>
          <tr><th align='left'>Tests</th><td colspan='3'>${testResultSummary}</td></tr>
        </table>
        ${failedTests}
        <p><a href='${env.BUILD_URL}'>Build</a> | <a href='${env.BUILD_URL}testReport/'>Test Report</a> | <a href='${env.BUILD_URL}artifact/test/test_results/'>JUnit Artifacts</a></p>
    """

    if (JIRA_ID) {
        def comment = [ body: "Jenkins pipeline build result: ${status}" ]
        jiraAddComment site: 'JIRA', idOrKey: JIRA_ID, failOnError: false, input: comment
        mail charset: 'UTF-8', mimeType: 'text/html', to: "${emailList}", body: "${emailBody}", subject: "🥷 ${status}: ${env.JOB_NAME} #${env.BUILD_NUMBER} - ${JIRA_ID}"
    } else {
        mail charset: 'UTF-8', mimeType: 'text/html', to: "${emailList}", body: "${emailBody}", subject: "🥷 ${status}: ${env.JOB_NAME} #${env.BUILD_NUMBER}"
    }
}

void publishTestResults() {
    junit allowEmptyResults:true, testResults: '**/test/test_results/*.xml'
    archiveArtifacts artifacts: '**/test/test_results/*.xml', allowEmptyArchive: true
}

void ensureGotestsum() {
    sh '''
        if ! command -v gotestsum >/dev/null 2>&1 || ! gotestsum --version 2>/dev/null | grep -q 'v1.13.0'; then
          GO111MODULE=on GOBIN=/space/go/bin go install gotest.tools/gotestsum@v1.13.0
        fi
    '''
}

String goTestOverride(String junitFile, String suite = '') {
    def scope = suite ? "--suite ${suite} " : ''
    return "GO_TEST='python3 -B test/eks-config/check_report.py run ${scope}--junitfile ${junitFile} --'"
}

void runTests() {
    ensureGotestsum()
    // The EKS plan runs these checks on its agent before acquiring the lock.
    if (params.E2E_RUNTIME != 'eks') {
        sh 'python3 -B -m unittest discover -s test/eks-config'
    }
    sh """
        mkdir -p test/test_results
        rm -f test/test_results/unit-tests.xml test/test_results/upgrade-runner.xml
        make test-upgrade-runner ${goTestOverride('test/test_results/upgrade-runner.xml')}
        make test ${goTestOverride('test/test_results/unit-tests.xml')}
        make test-haproxy-integration
    """
}

void runMinikubeSetup(String profile = 'minikube', boolean reuse = false, boolean setupIstio = true) {
    sh """
        make e2e-setup-minikube IMG=${operatorRepo}:${VERSION} MINIKUBE_PROFILE=${profile} MINIKUBE_REUSE=${reuse} E2E_SETUP_ISTIO=${setupIstio}
    """
}

void runE2eTests(String scope = 'cluster', String installMode = 'fresh', String profile = 'minikube') {
    if (!(installMode in ['fresh', 'upgrade'])) {
        error "Unsupported E2E install mode '${installMode}'. Supported modes: fresh, upgrade"
    }

    if (installMode == 'upgrade') {
        if (scope != 'cluster') {
            error "Upgrade e2e flow only supports the cluster suite target."
        }
        ensureGotestsum()
        def candidateOperatorImage = "${operatorRepo}:${VERSION}-candidate"
        sh """
            make e2e-test-upgrade-cluster IMG=${operatorRepo}:${VERSION} E2E_UPGRADE_TARGET_IMAGE=${candidateOperatorImage} MINIKUBE_PROFILE=${profile} ${goTestOverride("test/test_results/e2e-upgrade-cluster-${profile}.xml", 'upgrade-cluster')}
        """
        return
    }

    if (!(scope in ['cluster', 'dynamic-host', 'dynamic-drain', 'dynamic-hpa', 'volume-resize'])) {
        error "Unsupported E2E scope '${scope}'. Supported scopes: cluster, dynamic-host, dynamic-drain, dynamic-hpa, volume-resize"
    }
    ensureGotestsum()
    sh """
        make e2e-test-${scope} IMG=${operatorRepo}:${VERSION} MINIKUBE_PROFILE=${profile} ${goTestOverride("test/test_results/e2e-${scope}-${profile}.xml", scope)}
    """
}

void runMinikubeCleanup(String profile = 'minikube', boolean reuse = false) {
    sh """
        make e2e-cleanup-minikube MINIKUBE_PROFILE=${profile} MINIKUBE_REUSE=${reuse}
    """
}

// Istio e2e tests run on the same minikube cluster as the cluster-scoped suite.
// `make e2e-setup-minikube` installs Istio only when E2E_SETUP_ISTIO=true.
void runIstioE2eTests(String profile = 'minikube') {
    ensureGotestsum()
    sh """
        make e2e-test-istio IMG=${operatorRepo}:${VERSION} E2E_ISTIO_AMBIENT=true MINIKUBE_PROFILE=${profile} ${goTestOverride("test/test_results/e2e-istio-${profile}.xml", 'istio')}
    """
}

// ---------------------------------------------------------------------------
// EKS / ECR helper functions
// AWS credentials are bound using the 'KUBE_NINJAS_OPS_AWS_JENKINS' credential ID.
// AWS_ACCOUNT_ID is resolved via 'aws sts get-caller-identity' inside withEksCredentials.
// EKS_MARKLOGIC_IMAGE_VERSION is derived at runtime from AWS_ACCOUNT_ID + EKS_MARKLOGIC_IMAGE_TAG.
// ---------------------------------------------------------------------------

void withEksCredentials(Closure body) {
    withCredentials([[$class: 'AmazonWebServicesCredentialsBinding',
                      credentialsId: 'KUBE_NINJAS_OPS_AWS_JENKINS',
                      accessKeyVariable: 'AWS_ACCESS_KEY_ID',
                      secretKeyVariable: 'AWS_SECRET_ACCESS_KEY']]) {
        // Resolve account ID via STS — no account number is hardcoded in this file.
        env.AWS_ACCOUNT_ID = sh(returnStdout: true,
            script: 'aws sts get-caller-identity --query Account --output text').trim()
        // Construct the ECR image URL; tag is configurable via the EKS_MARKLOGIC_IMAGE_TAG parameter.
        env.EKS_MARKLOGIC_IMAGE_VERSION = "${env.AWS_ACCOUNT_ID}.dkr.ecr.us-west-1.amazonaws.com/jenkins-kube-ninjas/marklogic-server-ubi-rootless:${params.EKS_MARKLOGIC_IMAGE_TAG}"
        body()
    }
}

// One persistent cluster, so each suite must release the operator before the next install.
List eksTestPlan(String mode, String scope, boolean istio, boolean vac) {
    if (!(mode in ['fresh', 'upgrade']) || !(scope in ['cluster', 'namespace-only', 'both'])) {
        error "EKS supports fresh/upgrade with cluster, namespace-only or both."
    }
    if (vac && mode != 'fresh') {
        error "VERIFY_VAC=true requires a fresh EKS run."
    }
    def suites = []
    if (scope != 'namespace-only') {
        suites << (mode == 'upgrade' ? 'upgrade-cluster' : 'cluster')
        if (mode == 'fresh' && istio) { suites << 'istio' }
        if (vac) { suites << 'vac' }
    }
    if (scope != 'cluster') {
        suites << (mode == 'upgrade' ? 'upgrade-namespace' : 'namespace')
        if (vac) { suites << 'namespace-vac' }
    }
    return suites
}

void checkEKSBoundary() {
    withEksCredentials {
        sh 'make e2e-verify-eks-clean'
    }
}

void runEKSSuite(String suite, String parallelism) {
    def target = suite == 'cluster' ? 'e2e-test-eks' : "e2e-test-eks-${suite}"
    def report = "test/test_results/e2e-eks-${suite}.xml"
    withEksCredentials {
        sh """
            set -eu
            make ${target} \
              E2E_MARKLOGIC_IMAGE_VERSION="${env.EKS_MARKLOGIC_IMAGE_VERSION}" \
              E2E_TEST_PARALLELISM=${parallelism} E2E_TOP_LEVEL_PARALLELISM=${parallelism} \
              E2E_TEST_TIMEOUT=120m E2E_UPGRADE_CLUSTER_TEST_TIMEOUT=150m \
              E2E_UPGRADE_HELM_NAMESPACE_TEST_TIMEOUT=90m \
              ${goTestOverride(report, suite)}
        """
    }
}

void runEKSPlan(List suites, String parallelism) {
    // Test Python and build the read-only probe before taking the lock or using AWS credentials.
    sh 'python3 -B -m unittest discover -s test/eks-config'
    sh 'make -B eks-test-inventory'
    ensureGotestsum()
    if (!(params.EKS_MARKLOGIC_IMAGE_TAG ==~ /[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}/)) {
        error 'Set EKS_MARKLOGIC_IMAGE_TAG to an ECR image tag.'
    }
    if (params.VERIFY_ISTIO_AMBIENT && !suites.contains('istio')) {
        echo 'Istio skipped: requires fresh with cluster or both.'
    }
    def revision = sh(script: 'git rev-parse --short=12 HEAD', returnStdout: true).trim()
    // Allow setup, per-suite timeouts and bounded cleanup checks.
    def minutes = 60
    for (String suite : suites) {
        minutes += ['cluster':120, 'namespace':60, 'istio':60, 'vac':90, 'namespace-vac':90,
                    'upgrade-cluster':150, 'upgrade-namespace':90][suite] + 10
    }
    lock(resource: 'jenkinsKubeNinjasEksCluster', inversePrecedence: true) {
        withEnv(["KUBECONFIG=${pwd(tmp: true)}/eks-${env.BUILD_NUMBER}.config",
                 "EKS_OPERATOR_TAG=ci-${revision}-${env.BUILD_NUMBER}"]) {
            // Do not enter the scale-down path until we know the cluster was idle.
            stage('EKS preflight') {
                timeout(time: 10, unit: 'MINUTES') {
                    withEksCredentials { sh 'make e2e-preflight-eks' }
                }
            }
            String failureBeforeCleanup = null
            try {
                timeout(time: minutes, unit: 'MINUTES') {
                    stage('EKS setup') {
                        withEksCredentials {
                            sh(suites.contains('istio') ? 'make e2e-setup-eks-istio' : 'make e2e-setup-eks')
                        }
                        checkEKSBoundary()
                    }
                    for (String suite : suites) {
                        stage("EKS ${suite}") {
                            catchError(buildResult: 'FAILURE', stageResult: 'FAILURE', catchInterruptions: false) {
                                runEKSSuite(suite, parallelism)
                            }
                            // A failed test can be followed by another suite only on a clean cluster.
                            checkEKSBoundary()
                        }
                    }
                }
            } catch (Throwable failure) {
                failureBeforeCleanup = failure.toString()
                throw failure
            } finally {
                // Never let a queued build acquire the lock before scale-down has finished.
                try {
                    stage('EKS cleanup') {
                        // Include the ACTIVE waiter, scaling request and the 20-minute idle check.
                        timeout(time: 45, unit: 'MINUTES') {
                            withEksCredentials { sh 'make e2e-cleanup-eks' }
                        }
                    }
                } catch (Throwable cleanupFailure) {
                    if (failureBeforeCleanup == null) { throw cleanupFailure }
                    if (cleanupFailure instanceof InterruptedException) {
                        echo "EKS failed before cleanup was interrupted: ${failureBeforeCleanup}"
                        throw cleanupFailure
                    }
                    echo "EKS cleanup also failed: ${cleanupFailure.message}. Check worker and volume cleanup."
                }
            }
        }
    }
}

void runHelmNamespaceScopedE2eTests(String installMode = 'fresh', String profile = 'minikube') {
    if (!(installMode in ['fresh', 'upgrade'])) {
        error "Unsupported E2E install mode '${installMode}'. Supported modes: fresh, upgrade"
    }

    if (installMode == 'upgrade') {
        ensureGotestsum()
        sh """
            make e2e-test-upgrade-helm-namespace IMG=${operatorRepo}:${VERSION} E2E_UPGRADE_TARGET_IMAGE=${operatorRepo}:${VERSION}-candidate MINIKUBE_PROFILE=${profile} ${goTestOverride("test/test_results/e2e-upgrade-helm-${profile}.xml", 'upgrade-namespace')}
        """
        return
    }

    ensureGotestsum()
    sh """
        make e2e-test-helm-namespace IMG=${operatorRepo}:${VERSION} MINIKUBE_PROFILE=${profile} ${goTestOverride("test/test_results/e2e-helm-${profile}.xml", 'namespace')}
    """
}

// Dynamically extracts dependent container image references from their canonical
// sources and triggers the BlackDuck scan job with the full CONTAINER_IMAGES list.
// PUBLISH_IMAGE=true also prepends the published operator registry image.
void runBlackDuckScan() {
    def fluentBitImage = sh(returnStdout: true, script: "grep -E '^export FLUENT_BIT_IMAGE' Makefile | cut -d'=' -f2 | tr -d ' '").trim()
    def haProxyImage   = sh(returnStdout: true, script: "grep -oE 'haproxytech/haproxy:alpine-[0-9.]+' Makefile | head -1").trim()
    def ubi9Image      = sh(returnStdout: true, script: "grep -oE 'redhat/ubi9:[0-9.]+' pkg/k8sutil/statefulset.go | head -1").trim()

    if (!fluentBitImage) { error "runBlackDuckScan: could not resolve FLUENT_BIT_IMAGE from Makefile" }
    if (!haProxyImage)   { error "runBlackDuckScan: could not resolve HAProxy image from Makefile" }
    if (!ubi9Image)      { error "runBlackDuckScan: could not resolve UBI9 image from pkg/k8sutil/statefulset.go" }

    def dependentImages = "${fluentBitImage},${haProxyImage},${ubi9Image}"

    def containerImages
    if (params.PUBLISH_IMAGE) {
        containerImages = "${operatorRegistry}/${operatorRepo}:${VERSION}-${branchNameTag}-${timeStamp},${dependentImages}"
    } else {
        containerImages = dependentImages
    }

    build job: 'securityscans/Blackduck/KubeNinjas/kubernetes-operator',
          wait: false,
          parameters: [
              string(name: 'branch',           value: "${env.BRANCH_NAME}"),
              string(name: 'CONTAINER_IMAGES', value: containerImages)
          ]
}

/**
 * Publishes the built Docker image to the internal Artifactory registry.
 * Tags the image with multiple tags (version-specific, branch-specific, latest).
 * Requires Artifactory credentials.
 */
void publishToInternalRegistry() {
    withCredentials([usernamePassword(credentialsId: 'builder-credentials-artifactory', passwordVariable: 'docker_password', usernameVariable: 'docker_user')]) {
        
        sh """
            # make sure to logout first to avoid issues with cached credentials
            docker logout ${operatorRegistry}
            echo "${docker_password}" | docker login --username ${docker_user} --password-stdin ${operatorRegistry}

            # Create tags
            docker tag ${operatorRepo}:${VERSION} ${operatorRegistry}/${operatorRepo}:${VERSION}
            docker tag ${operatorRepo}:${VERSION} ${operatorRegistry}/${operatorRepo}:${VERSION}-${branchNameTag}
            docker tag ${operatorRepo}:${VERSION} ${operatorRegistry}/${operatorRepo}:${VERSION}-${branchNameTag}-${timeStamp}
            docker tag ${operatorRepo}:${VERSION} ${operatorRegistry}/${operatorRepo}:latest

            # Push images to internal registry
            docker push ${operatorRegistry}/${operatorRepo}:${VERSION}
            docker push ${operatorRegistry}/${operatorRepo}:${VERSION}-${branchNameTag}
            docker push ${operatorRegistry}/${operatorRepo}:${VERSION}-${branchNameTag}-${timeStamp}
            docker push ${operatorRegistry}/${operatorRepo}:latest
        """
    }
}

pipeline {
    agent {
        label {
            label 'cld-kubernetes'
        }
    }
    options {
        checkoutToSubdirectory '.'
        buildDiscarder logRotator(artifactDaysToKeepStr: '20', artifactNumToKeepStr: '', daysToKeepStr: '30', numToKeepStr: '')
        skipStagesAfterUnstable()
    }
    
    triggers {
        // Trigger nightly builds on the develop branch
        parameterizedCron( env.BRANCH_NAME == 'develop' ? '''00 05 * * * % E2E_MARKLOGIC_IMAGE_VERSION=ml-docker-db-dev-tierpoint.bed-artifactory.bedford.progress.com/marklogic/marklogic-server-ubi-rootless:latest-12; E2E_SCOPE=both
                 00 05 * * * % E2E_MARKLOGIC_IMAGE_VERSION=ml-docker-db-dev-tierpoint.bed-artifactory.bedford.progress.com/marklogic/marklogic-server-ubi-rootless:latest-11; PUBLISH_IMAGE=false; E2E_SCOPE=both
                 00 07 * * * % E2E_MARKLOGIC_IMAGE_VERSION=ml-docker-db-dev-tierpoint.bed-artifactory.bedford.progress.com/marklogic/marklogic-server-ubi-rootless:latest-12; VERIFY_ISTIO_AMBIENT=true; E2E_SCOPE=both
                 30 05 * * * % E2E_RUNTIME=eks; E2E_SCOPE=cluster; VERIFY_ISTIO_AMBIENT=true''' : '')
    }

    environment {
        PATH = "/space/go/bin:${env.PATH}"
        // Both CI platforms provision an expandable default StorageClass.
        E2E_REQUIRE_VOLUME_RESIZE = 'true'
        E2E_REQUIRE_UPGRADE_TARGET_IMAGE = 'true'
        GOTOOLCHAIN = "go1.26.12+auto"
        MINIKUBE_HOME = "/space/minikube/"
        KUBECONFIG = "/space/.kube-config"
        GOPATH = "/space/go"
    }


    parameters {
        string(name: 'E2E_MARKLOGIC_IMAGE_VERSION', defaultValue: 'ml-docker-db-dev-tierpoint.bed-artifactory.bedford.progress.com/marklogic/marklogic-server-ubi9-rootless:12.1.1-ubi9-rootless-2.4.0', description: 'Docker image to use for tests.', trim: true)
        string(name: 'VERSION', defaultValue: '1.4.0', description: 'Version to tag the image with.', trim: true)
        choice(name: 'E2E_INSTALL_MODE', choices: ['fresh', 'upgrade'], description: 'Run the standard fresh-install e2e flow or the upgrade validation flow. Default is fresh.')
        choice(name: 'E2E_SCOPE', choices: ['namespace-only', 'cluster', 'both', 'dynamic-host', 'dynamic-drain', 'dynamic-hpa', 'volume-resize'], description: 'Combined test selector: namespace-only runs Helm namespace suite, cluster runs full cluster suite, both runs cluster+namespace in parallel on Minikube or serially on EKS. dynamic-host, dynamic-drain, dynamic-hpa and volume-resize run focused cluster tests. dynamic-hpa covers real-HPA scaling with busy PVC/emptyDir teardown.')
        choice(name: 'E2E_RUNTIME', choices: ['minikube', 'eks'], description: 'Execution runtime for e2e tests. minikube runs profile-parallel shards; eks uses a shared cluster for fresh or upgrade.')
        choice(name: 'E2E_KUBERNETES_VERSION', choices: ['v1.36.6', 'v1.37.2', 'v1.35.10'], description: 'Kubernetes version for minikube e2e clusters. Not used when E2E_RUNTIME=eks, which runs against the existing EKS cluster.')
        booleanParam(name: 'PUBLISH_IMAGE', defaultValue: false, description: 'Publish image to internal registry')
        string(name: 'emailList', defaultValue: emailList, description: 'List of email for build notification', trim: true)
        booleanParam(name: 'VERIFY_ISTIO_AMBIENT', defaultValue: true, description: 'Run Istio ambient mode e2e tests. For Minikube, Istio is installed only when this test path is selected; no dedicated cluster is created.')
        string(name: 'E2E_TOP_LEVEL_PARALLELISM', defaultValue: '', description: 'Max e2e test parallelism (integer 1-4). Defaults to 4 for EKS and 1 for minikube, because minikube profiles already run as parallel shards.', trim: true)
        string(name: 'EKS_MARKLOGIC_IMAGE_TAG', defaultValue: 'latest-12', description: 'MarkLogic image tag to pull from the EKS ECR registry when E2E_RUNTIME=eks. The full ECR URL is constructed at runtime from the AWS account ID resolved via STS.', trim: true)
        booleanParam(name: 'E2E_REQUIRE_OBJECT_STORAGE_FIXTURE', defaultValue: false, description: 'Fail object-storage lifecycle tests if the agent lacks a private E2E_OBJECT_STORAGE_FIXTURE supporting AWS token clearing. Applies to full suites.')
        booleanParam(name: 'VERIFY_VAC', defaultValue: false, description: 'Run VolumeAttributesClass tests for each selected EKS scope. Requires E2E_RUNTIME=eks, E2E_INSTALL_MODE=fresh, and an EKS cluster on Kubernetes 1.34+ with the EBS CSI driver; creates billable gp3 volumes.')
    }

    stages {
        stage('Pre-Build-Check') {
            steps {
                preBuildCheck()
            }
            post {
                failure {
                    script { env.FAILED_STAGE = 'Pre-Build-Check' }
                }
                unstable {
                    script { env.FAILED_STAGE = 'Pre-Build-Check' }
                }
            }
        }

        stage('Run-tests') {
            steps {
                runTests()
            }
            post {
                failure {
                    script { env.FAILED_STAGE = 'Run-tests' }
                }
                unstable {
                    script { env.FAILED_STAGE = 'Run-tests' }
                }
            }
        }

        // -----------------------------------------------------------------------
        // E2E Tests — run minikube shards in one shell step using background jobs.
        // This avoids Jenkins branch scheduling behavior and makes parallelism
        // explicit at the process level: cluster-scoped shard and namespace-scoped
        // shard run concurrently, each with its own MINIKUBE_PROFILE, KUBECONFIG,
        // and MINIKUBE_HOME.
        // -----------------------------------------------------------------------
        stage('E2E Tests') {
            steps {
                script {
                    def runOnEks = params.E2E_RUNTIME == 'eks'
                    def runClusterScoped = params.E2E_SCOPE in ['cluster', 'both', 'dynamic-host', 'dynamic-drain', 'dynamic-hpa', 'volume-resize']
                    def runNamespaceScoped = params.E2E_SCOPE in ['namespace-only', 'both']
                    def clusterScope = params.E2E_SCOPE in ['dynamic-host', 'dynamic-drain', 'dynamic-hpa', 'volume-resize'] ? params.E2E_SCOPE : 'cluster'
                    def topLevelParallelism = env.E2E_TOP_LEVEL_PARALLELISM

                    if (!runClusterScoped && !runNamespaceScoped) {
                        echo "No e2e suites selected (E2E_SCOPE=${params.E2E_SCOPE}); skipping e2e tests."
                        return
                    }

                    if (params.E2E_INSTALL_MODE == 'upgrade') {
                        if (clusterScope != 'cluster') {
                            error "E2E_INSTALL_MODE='upgrade' supports E2E_SCOPE values: cluster, namespace-only, both."
                        }
                    }

                    if (params.VERIFY_VAC && (!runOnEks || params.E2E_INSTALL_MODE != 'fresh')) {
                        error "VERIFY_VAC=true requires E2E_RUNTIME='eks' and E2E_INSTALL_MODE='fresh'; Minikube has no VAC-capable CSI driver."
                    }

                    if (runOnEks) {
                        runEKSPlan(eksTestPlan(params.E2E_INSTALL_MODE, params.E2E_SCOPE,
                                               params.VERIFY_ISTIO_AMBIENT, params.VERIFY_VAC), topLevelParallelism)
                        return
                    }

                    ensureGotestsum()

                    def clusterMinikubeProfile = 'e2e-cluster'
                    def namespaceMinikubeProfile = 'e2e-namespace'
                    def runIstio = params.E2E_INSTALL_MODE == 'fresh' && runClusterScoped && clusterScope == 'cluster' && params.VERIFY_ISTIO_AMBIENT
                    def clusterSetupIstio = runIstio ? 'true' : 'false'
                    def clusterGoTestOverride = goTestOverride("test/test_results/e2e-${clusterScope}-${clusterMinikubeProfile}.xml", clusterScope)
                    def clusterUpgradeGoTestOverride = goTestOverride("test/test_results/e2e-upgrade-cluster-${clusterMinikubeProfile}.xml", 'upgrade-cluster')
                    def namespaceGoTestOverride = goTestOverride("test/test_results/e2e-helm-${namespaceMinikubeProfile}.xml", 'namespace')
                    def namespaceUpgradeGoTestOverride = goTestOverride("test/test_results/e2e-upgrade-helm-${namespaceMinikubeProfile}.xml", 'upgrade-namespace')
                    def istioGoTestOverride = goTestOverride("test/test_results/e2e-istio-${clusterMinikubeProfile}.xml", 'istio')
                    def candidateOperatorImage = "${operatorRepo}:${VERSION}-candidate"
                    def operatorImage = params.E2E_INSTALL_MODE == 'upgrade' ? candidateOperatorImage : "${operatorRepo}:${VERSION}"
                    // The full suite includes long-running HPA and drain scenarios at Minikube's default parallelism of one.
                    def clusterTimeoutOverride = clusterScope == 'cluster' ? 'E2E_TEST_TIMEOUT=120m ' : ''
                    // The upgrade test reruns the full suite after upgrading, so its outer budget must exceed the inner one.
                    def clusterUpgradeTimeoutOverride = 'E2E_TEST_TIMEOUT=120m E2E_UPGRADE_CLUSTER_TEST_TIMEOUT=150m '
                    def clusterTestCommand = params.E2E_INSTALL_MODE == 'upgrade'
                        ? "make e2e-test-upgrade-cluster IMG=${operatorRepo}:${VERSION} E2E_UPGRADE_TARGET_IMAGE=${candidateOperatorImage} MINIKUBE_PROFILE=${clusterMinikubeProfile} ${clusterUpgradeTimeoutOverride}${clusterUpgradeGoTestOverride}"
                        : "make e2e-test-${clusterScope} IMG=${operatorRepo}:${VERSION} MINIKUBE_PROFILE=${clusterMinikubeProfile} ${clusterTimeoutOverride}${clusterGoTestOverride}"
                    def namespaceTestCommand = params.E2E_INSTALL_MODE == 'upgrade'
                        ? "make e2e-test-upgrade-helm-namespace IMG=${operatorRepo}:${VERSION} E2E_UPGRADE_TARGET_IMAGE=${candidateOperatorImage} MINIKUBE_PROFILE=${namespaceMinikubeProfile} ${namespaceUpgradeGoTestOverride}"
                        : "make e2e-test-helm-namespace IMG=${operatorRepo}:${VERSION} MINIKUBE_PROFILE=${namespaceMinikubeProfile} ${namespaceGoTestOverride}"

                    sh """
                        set -euo pipefail

                        run_cluster_shard() {
                            export MINIKUBE_PROFILE='${clusterMinikubeProfile}'
                            export KUBECONFIG='/space/.kube-config-cluster'
                            export MINIKUBE_HOME='/space/minikube-cluster/'
                            trap 'make e2e-cleanup-minikube MINIKUBE_PROFILE=${clusterMinikubeProfile} MINIKUBE_REUSE=false' EXIT
                            # Apply configurable parallelism across all minikube e2e paths.
                            export E2E_TOP_LEVEL_PARALLELISM='${topLevelParallelism}'
                            export E2E_TEST_PARALLELISM='${topLevelParallelism}'

                            echo '=====Starting cluster-scoped shard====='
                            make e2e-setup-minikube IMG=${operatorImage} MINIKUBE_PROFILE=${clusterMinikubeProfile} MINIKUBE_REUSE=false E2E_SETUP_ISTIO=${clusterSetupIstio}
                            ${clusterTestCommand}
                            if [ '${runIstio}' = 'true' ]; then
                                make e2e-test-istio IMG=${operatorRepo}:${VERSION} E2E_ISTIO_AMBIENT=true MINIKUBE_PROFILE=${clusterMinikubeProfile} ${istioGoTestOverride}
                            else
                                echo '=====Istio tests skipped for cluster shard====='
                            fi
                            echo '=====Cluster-scoped shard complete====='
                        }

                        run_namespace_shard() {
                            export MINIKUBE_PROFILE='${namespaceMinikubeProfile}'
                            export KUBECONFIG='/space/.kube-config-namespace'
                            export MINIKUBE_HOME='/space/minikube-namespace/'
                            trap 'make e2e-cleanup-minikube MINIKUBE_PROFILE=${namespaceMinikubeProfile} MINIKUBE_REUSE=false' EXIT
                            export E2E_TOP_LEVEL_PARALLELISM='${topLevelParallelism}'
                            export E2E_TEST_PARALLELISM='${topLevelParallelism}'

                            echo '=====Starting namespace-scoped shard====='
                            make e2e-setup-minikube IMG=${operatorImage} MINIKUBE_PROFILE=${namespaceMinikubeProfile} MINIKUBE_REUSE=false E2E_SETUP_ISTIO=false
                            ${namespaceTestCommand}
                            echo '=====Namespace-scoped shard complete====='
                        }

                        cluster_pid=''
                        namespace_pid=''

                        if [ '${runClusterScoped}' = 'true' ]; then
                            (run_cluster_shard) &
                            cluster_pid=\$!
                        fi

                        if [ '${runNamespaceScoped}' = 'true' ]; then
                            (run_namespace_shard) &
                            namespace_pid=\$!
                        fi

                        rc=0

                        if [ -n "\$cluster_pid" ]; then
                            if ! wait "\$cluster_pid"; then
                                rc=1
                            fi
                        fi

                        if [ -n "\$namespace_pid" ]; then
                            if ! wait "\$namespace_pid"; then
                                rc=1
                            fi
                        fi

                        exit "\$rc"
                    """
                }
            }
            post {
                failure {
                    script { env.FAILED_STAGE = 'E2E Tests' }
                }
                unstable {
                    script { env.FAILED_STAGE = 'E2E Tests' }
                }
            }
        }

        // Publish image to internal registries (conditional)
        stage('Publish Image') {
            when {
                    anyOf {
                        branch 'develop'
                        expression { return params.PUBLISH_IMAGE }
                    }
            }
            steps {
                publishToInternalRegistry()
            }
            post {
                failure {
                    script { env.FAILED_STAGE = 'Publish Image' }
                }
                unstable {
                    script { env.FAILED_STAGE = 'Publish Image' }
                }
            }
        }

        stage('Run-BlackDuck-Scan') {
            when {
                branch pattern: '^(develop|main|release.*)$', comparator: 'REGEXP'
            }
            steps {
                runBlackDuckScan()
            }
            post {
                failure {
                    script { env.FAILED_STAGE = 'Run-BlackDuck-Scan' }
                }
                unstable {
                    script { env.FAILED_STAGE = 'Run-BlackDuck-Scan' }
                }
            }
        }
        
    }

    post {
        always {
            publishTestResults()
        }
        success {
            resultNotification('✅ Success')
        }
        failure {
            resultNotification('❌ Failure')
        }
        unstable {
            resultNotification('⚠️ Unstable')
        }
        aborted {
            resultNotification('🚫 Aborted')
        }
    }
}
