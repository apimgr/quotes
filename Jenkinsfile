def buildTarget(String goos, String goarch, String extension, String stashName) {
    def releaseFiles = ["${BINDIR}/quotes-${goos}-${goarch}${extension}", "${BINDIR}/quotes-cli-${goos}-${goarch}${extension}"]
    if (goos != 'freebsd') {
        releaseFiles << "${BINDIR}/quotes-cli-gui-${goos}-${goarch}${extension}"
    }
    withEnv(["GOOS=${goos}", "GOARCH=${goarch}", "BINARY_EXT=${extension}"]) {
        sh 'mkdir -p "${PROJECT_TMP_DIR}/go/release" "${BINDIR}"'
        sh '''
            docker run --rm \
                --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                -v "${WORKSPACE}:/app" \
                -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \
                -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
                -v "${GO_BUILD}:/usr/local/share/go/cache" \
                -w /app \
                -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false \
                -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
                -e PROJECT_TMP_DIR -e PROJECT_NAME -e GOOS -e GOARCH -e BINARY_EXT -e LDFLAGS \
                casjaysdev/go:latest sh -c '\
                    go build -trimpath -ldflags "$LDFLAGS" -o "$PROJECT_TMP_DIR/go/release/$PROJECT_NAME-$GOOS-$GOARCH$BINARY_EXT" ./src && \
                    go build -trimpath -ldflags "$LDFLAGS" -o "$PROJECT_TMP_DIR/go/release/$PROJECT_NAME-cli-$GOOS-$GOARCH$BINARY_EXT" ./src/client && \
                    if [ "$GOOS" != freebsd ]; then go build -trimpath -tags gui -ldflags "$LDFLAGS" -o "$PROJECT_TMP_DIR/go/release/$PROJECT_NAME-cli-gui-$GOOS-$GOARCH$BINARY_EXT" ./src/client; fi'
        '''
        sh "set -e; cp \"${PROJECT_TMP_DIR}/go/release/quotes-${goos}-${goarch}${extension}\" \"${BINDIR}/\"; cp \"${PROJECT_TMP_DIR}/go/release/quotes-cli-${goos}-${goarch}${extension}\" \"${BINDIR}/\"; " + (goos == 'freebsd' ? '' : "cp \"${PROJECT_TMP_DIR}/go/release/quotes-cli-gui-${goos}-${goarch}${extension}\" \"${BINDIR}/\"")
        stash name: stashName, includes: releaseFiles.join(',')
    }
}

pipeline {
    agent none

    triggers {
        cron('0 3 * * *\n0 4 * * *')
    }

    options {
        disableConcurrentBuilds()
        timeout(time: 90, unit: 'MINUTES')
        timestamps()
    }

    environment {
        PROJECT_NAME = 'quotes'
        PROJECT_ORG = 'apimgr'
        INTERNAL_NAME = 'quotes'
        GIT_FQDN = 'github.com'
        GIT_TOKEN = credentials('github-token')
        REGISTRY = "ghcr.io/${PROJECT_ORG}/${INTERNAL_NAME}"
        PROJECT_TMP_DIR = "${env.TMPDIR ?: env.HOME + '/.local/tmp'}/${PROJECT_ORG}/${INTERNAL_NAME}"
        GO_CACHE = "${PROJECT_TMP_DIR}/go/mod"
        GO_BUILD = "${PROJECT_TMP_DIR}/go/build"
        BINDIR = 'binaries'
        RELDIR = 'binaries'
    }

    stages {
        stage('Setup') {
            agent { label 'amd64' }
            steps {
                script {
                    env.COMMIT_ID = sh(script: 'git rev-parse --short=7 HEAD', returnStdout: true).trim()
                    env.BUILD_EPOCH = sh(script: 'date -u +%s', returnStdout: true).trim()
                    env.BUILD_DATE = sh(script: "date -u -d @${env.BUILD_EPOCH} +\"%Y-%m-%dT%H:%M:%SZ\"", returnStdout: true).trim()
                    if ((env.TAG_NAME ?: '') ==~ /^\d{14}-beta$/) {
                        env.VERSION = env.TAG_NAME
                        env.BUILD_TYPE = 'beta'
                    } else if (env.TAG_NAME) {
                        env.VERSION = env.TAG_NAME.replaceFirst('^v', '')
                        env.BUILD_TYPE = 'release'
                    } else if (env.BRANCH_NAME == 'main') {
                        env.VERSION = env.COMMIT_ID
                        env.BUILD_TYPE = 'devel'
                    } else {
                        env.VERSION = env.COMMIT_ID + '-dev'
                        env.BUILD_TYPE = 'dev'
                    }
                    env.OFFICIAL_SITE = fileExists('site.txt') ? readFile('site.txt').trim() : (env.OFFICIAL_SITE ?: '')
                    env.LDFLAGS = "-s -w -X main.Version=${env.VERSION} -X main.CommitID=${env.COMMIT_ID} -X main.BuildEpoch=${env.BUILD_EPOCH} -X main.OfficialSite=${env.OFFICIAL_SITE}"
                }
                sh 'mkdir -p "${PROJECT_TMP_DIR}/runs" "${GO_CACHE}" "${GO_BUILD}" "${PROJECT_TMP_DIR}/go/bin" "${PROJECT_TMP_DIR}/go/release"'
                echo "Build type: ${BUILD_TYPE}; version: ${VERSION}"
            }
        }

        stage('Build') {
            parallel {
                stage('Linux AMD64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('linux', 'amd64', '', 'linux-amd64') } }
                }
                stage('Linux ARM64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('linux', 'arm64', '', 'linux-arm64') } }
                }
                stage('Darwin AMD64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('darwin', 'amd64', '', 'darwin-amd64') } }
                }
                stage('Darwin ARM64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('darwin', 'arm64', '', 'darwin-arm64') } }
                }
                stage('Windows AMD64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('windows', 'amd64', '.exe', 'windows-amd64') } }
                }
                stage('Windows ARM64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('windows', 'arm64', '.exe', 'windows-arm64') } }
                }
                stage('FreeBSD AMD64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('freebsd', 'amd64', '', 'freebsd-amd64') } }
                }
                stage('FreeBSD ARM64') {
                    agent { label 'amd64' }
                    steps { script { buildTarget('freebsd', 'arm64', '', 'freebsd-arm64') } }
                }
            }
        }

        stage('Lint') {
            agent { label 'amd64' }
            steps {
                sh '''
                    docker run --rm \
                        --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                        -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \
                        -v "${PROJECT_TMP_DIR}:/tmp/${PROJECT_ORG}/${INTERNAL_NAME}" \
                        -v "${WORKSPACE}:/app" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
                        -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
                        -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
                        casjaysdev/go:latest sh -c 'go vet ./... && staticcheck ./...'
                '''
            }
        }

        stage('Test') {
            agent { label 'amd64' }
            steps {
                sh '''
                    docker run --rm \
                        --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                        -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \
                        -v "${WORKSPACE}:/app" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
                        -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
                        -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false \
                        -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
                        -e PROJECT_TMP_DIR -e PROJECT_ORG -e INTERNAL_NAME \
                        -e TMPDIR="/tmp/${PROJECT_ORG}/${INTERNAL_NAME}/runs" \
                        casjaysdev/go:latest sh -c '\
                            COVDIR=$(mktemp -d "$TMPDIR/${INTERNAL_NAME}-XXXXXX"); \
                            trap "rm -r -- \$COVDIR" EXIT; \
                            mkdir -p "\$COVDIR/data"; \
                            chmod 0711 "\$COVDIR"; \
                            go vet ./... && TMPDIR="\$COVDIR" go test -cover ./... -args -test.gocoverdir="\$COVDIR/data" && \
                            go test -tags gui ./src/client && \
                            go tool covdata textfmt -i="\$COVDIR/data" -o="\$COVDIR/coverage.out" && \
                            PCT=$(go tool cover -func="\$COVDIR/coverage.out" | awk "/^total:/ {gsub(\"%\",\"\",\$3); print int(\$3)}"); \
                            [ "$PCT" -ge 60 ] || { echo "coverage $PCT% is below 60%"; exit 1; }'
                '''
            }
        }

        stage('Security') {
            parallel {
                stage('Secret Scan') {
                    agent { label 'amd64' }
                    steps {
                        script {
                            def fullHistory = !env.GIT_PREVIOUS_COMMIT || currentBuild.getBuildCauses().any { cause ->
                                cause.class.name.endsWith('TimerTriggerCause') || cause.class.name.endsWith('UserIdCause')
                            }
                            env.TRUFFLEHOG_FULL_HISTORY = fullHistory ? 'true' : 'false'
                        }
                        sh '''
                            docker run --rm \
                                --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                                -v "${WORKSPACE}:/repo" -w /repo \
                                -e TRUFFLEHOG_FULL_HISTORY -e GIT_PREVIOUS_COMMIT \
                                trufflesecurity/trufflehog:latest@sha256:9c7a8325d43a4af2960d3f21d61a08981d8a1bf0542e007efa2e47097e386452 \
                                sh -c 'if [ "$TRUFFLEHOG_FULL_HISTORY" = true ]; then trufflehog git file:///repo --results=verified --exclude-paths=.github/trufflehog-exclude.txt --fail; else trufflehog git file:///repo --since-commit "$GIT_PREVIOUS_COMMIT" --results=verified,unknown --exclude-paths=.github/trufflehog-exclude.txt --fail; fi'
                        '''
                    }
                }
                stage('Workflow Policy') {
                    agent { label 'amd64' }
                    steps {
                        sh '''
                            set -eu
                            truffle_image='trufflesecurity/trufflehog:'
                            truffle_tag='latest'
                            trivy_image='aquasec/trivy:'
                            trivy_tag='0[.]70[.]0'
                            if grep -nE "${truffle_image}${truffle_tag}([^@]|$)|${trivy_image}${trivy_tag}([^@]|$)" Jenkinsfile; then
                                echo 'ERROR: Jenkins Docker images must be pinned by sha256 digest'; exit 1
                            fi
                            if grep -R -nE '^\\s*pull_request_target\\s*:' .github/workflows .gitea/workflows .forgejo/workflows 2>/dev/null; then exit 1; fi
                            bad=$(grep -RnE '^\\s*uses:' .github/workflows .gitea/workflows .forgejo/workflows 2>/dev/null | grep -vE '@[0-9a-f]{40}([[:space:]]|$)' || true)
                            if [ -n "$bad" ]; then echo "$bad"; exit 1; fi
                        '''
                    }
                }
                stage('Vulnerability Scan') {
                    agent { label 'amd64' }
                    when { expression { fileExists('go.sum') } }
                    steps {
                        sh '''
                            docker run --rm \
                                --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                                -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \
                                -v "${WORKSPACE}:/app" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
                                -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
                                -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
                                casjaysdev/go:latest govulncheck ./...
                        '''
                    }
                }
                stage('License Scan') {
                    agent { label 'amd64' }
                    steps {
                        sh '''
                            docker run --rm \\
                                --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \\
                                -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \\
                                -v "${WORKSPACE}:/app" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \\
                                -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \\
                                -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \\
                                -e PROJECT_TMP_DIR \\
                                casjaysdev/go:latest \\
                                bash scripts/verify-licenses.sh
                        '''
                    }
                }
                stage('Image Scan') {
                    agent { label 'amd64' }
                    when { expression { fileExists('docker/Dockerfile') } }
                    steps {
                        sh '''
                            docker build -f docker/Dockerfile -t quotes:ci-scan .
                            docker run --rm --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                                -v /var/run/docker.sock:/var/run/docker.sock \
                                aquasec/trivy:0.70.0@sha256:be1190afcb28352bfddc4ddeb71470835d16462af68d310f9f4bca710961a41e image --exit-code 1 --severity CRITICAL,HIGH quotes:ci-scan
                            docker rmi quotes:ci-scan
                        '''
                    }
                }
            }
        }

        stage('Release') {
            agent { label 'amd64' }
            when { expression { env.BUILD_TYPE == 'release' } }
            steps {
                script {
                    ['linux-amd64', 'linux-arm64', 'darwin-amd64', 'darwin-arm64', 'windows-amd64', 'windows-arm64', 'freebsd-amd64', 'freebsd-arm64'].each { target -> unstash(target) }
                }
                sh '''
                    mkdir -p "${RELDIR}"
                    printf '%s\\n' "${VERSION}" > "${RELDIR}/version.txt"
                    tar --exclude='.git' --exclude='.github' --exclude='.gitea' --exclude='.forgejo' --exclude='binaries' --exclude='releases' --exclude='*.tar.gz' -czf "${RELDIR}/${PROJECT_NAME}-${VERSION}-source.tar.gz" .
                    docker run --rm --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \
                        -v "${WORKSPACE}:/app" -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \
                        -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" -v "${GO_BUILD}:/usr/local/share/go/cache" \
                        -w /app -e GOFLAGS=-buildvcs=false \
                        -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
                        -e PROJECT_TMP_DIR -e TMPDIR="${PROJECT_TMP_DIR}/runs" \
                        casjaysdev/go:latest cyclonedx-gomod mod -json -output "${RELDIR}/${PROJECT_NAME}-${VERSION}-sbom.cdx.json"
                    cd "${RELDIR}"
                    FILES=$(find . -maxdepth 1 -type f -printf '%f\\n' | sort)
                    sha256sum $FILES > sha256.txt
                    sha512sum $FILES > sha512.txt
                '''
                archiveArtifacts artifacts: 'binaries/*', fingerprint: true
            }
        }

        stage('Release: Beta') {
            agent { label 'amd64' }
            when { expression { env.BUILD_TYPE == 'beta' } }
            steps {
                script {
                    ['linux-amd64', 'linux-arm64', 'darwin-amd64', 'darwin-arm64', 'windows-amd64', 'windows-arm64', 'freebsd-amd64', 'freebsd-arm64'].each { target -> unstash(target) }
                }
                sh '''
                    mkdir -p "${RELDIR}"
                    printf '%s\\n' "${VERSION}" > "${RELDIR}/version.txt"
                    tar --exclude='.git' --exclude='.github' --exclude='.gitea' --exclude='.forgejo' --exclude='binaries' --exclude='releases' --exclude='*.tar.gz' -czf "${RELDIR}/${PROJECT_NAME}-${VERSION}-source.tar.gz" .
                    docker run --rm --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \\
                        -v "${WORKSPACE}:/app" -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \\
                        -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" -v "${GO_BUILD}:/usr/local/share/go/cache" \\
                        -w /app -e GOFLAGS=-buildvcs=false \\
                        -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \\
                        -e PROJECT_TMP_DIR -e TMPDIR="${PROJECT_TMP_DIR}/runs" \\
                        casjaysdev/go:latest cyclonedx-gomod mod -json -output "${RELDIR}/${PROJECT_NAME}-${VERSION}-sbom.cdx.json"
                    cd "${RELDIR}"
                    FILES=$(find . -maxdepth 1 -type f -printf '%f\\n' | sort)
                    sha256sum $FILES > sha256.txt
                    sha512sum $FILES > sha512.txt
                '''
                archiveArtifacts artifacts: 'binaries/*', fingerprint: true
            }
        }

        stage('Release: Devel') {
            agent { label 'amd64' }
            when {
                allOf {
                    expression { env.BUILD_TYPE == 'devel' }
                    expression {
                        def timerTriggered = !currentBuild.getBuildCauses('hudson.triggers.TimerTrigger$TimerTriggerCause').isEmpty()
                        def utcHour = new Date(currentBuild.startTimeInMillis).format('H', TimeZone.getTimeZone('UTC'))
                        !timerTriggered || utcHour == '3'
                    }
                }
            }
            steps {
                script {
                    ['linux-amd64', 'linux-arm64', 'darwin-amd64', 'darwin-arm64', 'windows-amd64', 'windows-arm64', 'freebsd-amd64', 'freebsd-arm64'].each { target -> unstash(target) }
                }
                sh '''
                    mkdir -p "${RELDIR}"
                    printf '%s\\n' "${VERSION}" > "${RELDIR}/version.txt"
                    tar --exclude='.git' --exclude='.github' --exclude='.gitea' --exclude='.forgejo' --exclude='binaries' --exclude='releases' --exclude='*.tar.gz' -czf "${RELDIR}/${PROJECT_NAME}-${VERSION}-source.tar.gz" .
                    docker run --rm --name "quotes-$(tr -dc 'a-z0-9' </dev/urandom | head -c8)" \\
                        -v "${WORKSPACE}:/app" -v "${PROJECT_TMP_DIR}:${PROJECT_TMP_DIR}" \\
                        -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" -v "${GO_BUILD}:/usr/local/share/go/cache" \\
                        -w /app -e GOFLAGS=-buildvcs=false \\
                        -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \\
                        -e PROJECT_TMP_DIR -e TMPDIR="${PROJECT_TMP_DIR}/runs" \\
                        casjaysdev/go:latest cyclonedx-gomod mod -json -output "${RELDIR}/${PROJECT_NAME}-${VERSION}-sbom.cdx.json"
                    cd "${RELDIR}"
                    FILES=$(find . -maxdepth 1 -type f -printf '%f\\n' | sort)
                    sha256sum $FILES > sha256.txt
                    sha512sum $FILES > sha512.txt
                '''
                archiveArtifacts artifacts: 'binaries/*', fingerprint: true
            }
        }

        stage('Docker') {
            agent { label 'amd64' }
            when {
                anyOf {
                    branch 'main'
                    buildingTag()
                }
            }
            steps {
                script {
                    def tags = "-t ${REGISTRY}:${COMMIT_ID}"
                    if (env.BUILD_TYPE == 'release') {
                        def yymm = new Date().format('yyMM')
                        tags += " -t ${REGISTRY}:${VERSION} -t ${REGISTRY}:latest -t ${REGISTRY}:${yymm}"
                    } else if (env.BUILD_TYPE == 'beta') {
                        tags += " -t ${REGISTRY}:beta"
                    }
                    sh 'printf "%s" "$GIT_TOKEN" | docker login "${REGISTRY%%/*}" -u "$PROJECT_ORG" --password-stdin'
                    sh """
                        docker buildx create --name multiarch-builder --use 2>/dev/null || docker buildx use multiarch-builder
                        docker buildx build -f docker/Dockerfile --platform linux/amd64,linux/arm64 \\
                            --build-arg VERSION='${VERSION}' --build-arg COMMIT_ID='${COMMIT_ID}' \\
                            --build-arg OFFICIAL_SITE='${OFFICIAL_SITE}' --build-arg BUILD_DATE='${BUILD_DATE}' \\
                            --build-arg BUILD_EPOCH='${BUILD_EPOCH}' \\
                            --label 'org.opencontainers.image.vendor=${PROJECT_ORG}' \\
                            --label 'org.opencontainers.image.authors=${PROJECT_ORG}' \\
                            --label 'org.opencontainers.image.title=${PROJECT_NAME}' \\
                            --label 'org.opencontainers.image.base.name=${PROJECT_NAME}' \\
                            --label 'org.opencontainers.image.description=${PROJECT_NAME} - public, read-only quote service' \\
                            --label 'org.opencontainers.image.licenses=MIT' \\
                            --label 'org.opencontainers.image.version=${VERSION}' \\
                            --label 'org.opencontainers.image.created=${BUILD_DATE}' \\
                            --label 'org.opencontainers.image.revision=${COMMIT_ID}' \\
                            --label 'org.opencontainers.image.url=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                            --label 'org.opencontainers.image.source=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                            --label 'org.opencontainers.image.documentation=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                            --label 'org.opencontainers.image.schema-version=${VERSION}' \\
                            --label 'org.opencontainers.image.vcs-type=Git' \\
                            --label 'com.github.containers.toolbox=false' \\
                            --label 'maintainer=${PROJECT_ORG}' \\
                            --annotation 'manifest:org.opencontainers.image.vendor=${PROJECT_ORG}' \\
                            --annotation 'manifest:org.opencontainers.image.authors=${PROJECT_ORG}' \\
                            --annotation 'manifest:org.opencontainers.image.title=${PROJECT_NAME}' \\
                            --annotation 'manifest:org.opencontainers.image.base.name=${PROJECT_NAME}' \\
                            --annotation 'manifest:org.opencontainers.image.description=${PROJECT_NAME} - public, read-only quote service' \\
                            --annotation 'manifest:org.opencontainers.image.licenses=MIT' \\
                            --annotation 'manifest:org.opencontainers.image.version=${VERSION}' \\
                            --annotation 'manifest:org.opencontainers.image.created=${BUILD_DATE}' \\
                            --annotation 'manifest:org.opencontainers.image.revision=${COMMIT_ID}' \\
                            --annotation 'manifest:org.opencontainers.image.url=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                            --annotation 'manifest:org.opencontainers.image.source=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                            --annotation 'manifest:org.opencontainers.image.documentation=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                            --annotation 'manifest:org.opencontainers.image.schema-version=${VERSION}' \\
                            --annotation 'manifest:org.opencontainers.image.vcs-type=Git' \\
                            --annotation 'manifest:com.github.containers.toolbox=false' \\
                            --annotation 'manifest:maintainer=${PROJECT_ORG}' \\
                            ${tags} --push .
                    """
                    sh "REQUIRE_OVERLAY='${env.TAG_NAME ? '1' : '0'}' sh scripts/check-image.sh '${REGISTRY}:${COMMIT_ID}'"
                }
            }
        }

        stage('Docker: Devel') {
            agent { label 'amd64' }
            when {
                allOf {
                    branch 'main'
                    expression {
                        def timerTriggered = !currentBuild.getBuildCauses('hudson.triggers.TimerTrigger$TimerTriggerCause').isEmpty()
                        def utcHour = new Date(currentBuild.startTimeInMillis).format('H', TimeZone.getTimeZone('UTC'))
                        !timerTriggered || utcHour == '4'
                    }
                }
            }
            steps {
                sh 'printf "%s" "$GIT_TOKEN" | docker login "${REGISTRY%%/*}" -u "$PROJECT_ORG" --password-stdin'
                sh """
                    docker buildx create --name multiarch-builder --use 2>/dev/null || docker buildx use multiarch-builder
                    docker buildx build -f docker/Dockerfile.dev --platform linux/amd64,linux/arm64 \\
                        --build-arg COMMIT_ID='${COMMIT_ID}' --build-arg OFFICIAL_SITE='${OFFICIAL_SITE}' \\
                        --build-arg BUILD_DATE='${BUILD_DATE}' --build-arg BUILD_EPOCH='${BUILD_EPOCH}' \\
                        --label 'org.opencontainers.image.vendor=${PROJECT_ORG}' \\
                        --label 'org.opencontainers.image.authors=${PROJECT_ORG}' \\
                        --label 'org.opencontainers.image.title=${PROJECT_NAME}' \\
                        --label 'org.opencontainers.image.base.name=${PROJECT_NAME}' \\
                        --label 'org.opencontainers.image.description=${PROJECT_NAME} - public, read-only quote service' \\
                        --label 'org.opencontainers.image.licenses=MIT' \\
                        --label 'org.opencontainers.image.version=${VERSION}' \\
                        --label 'org.opencontainers.image.created=${BUILD_DATE}' \\
                        --label 'org.opencontainers.image.revision=${COMMIT_ID}' \\
                        --label 'org.opencontainers.image.url=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                        --label 'org.opencontainers.image.source=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                        --label 'org.opencontainers.image.documentation=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                        --label 'org.opencontainers.image.schema-version=${VERSION}' \\
                        --label 'org.opencontainers.image.vcs-type=Git' \\
                        --label 'com.github.containers.toolbox=false' \\
                        --label 'maintainer=${PROJECT_ORG}' \\
                        --annotation 'manifest:org.opencontainers.image.vendor=${PROJECT_ORG}' \\
                        --annotation 'manifest:org.opencontainers.image.authors=${PROJECT_ORG}' \\
                        --annotation 'manifest:org.opencontainers.image.title=${PROJECT_NAME}' \\
                        --annotation 'manifest:org.opencontainers.image.base.name=${PROJECT_NAME}' \\
                        --annotation 'manifest:org.opencontainers.image.description=${PROJECT_NAME} - public, read-only quote service' \\
                        --annotation 'manifest:org.opencontainers.image.licenses=MIT' \\
                        --annotation 'manifest:org.opencontainers.image.created=${BUILD_DATE}' \\
                        --annotation 'manifest:org.opencontainers.image.revision=${COMMIT_ID}' \\
                        --annotation 'manifest:org.opencontainers.image.url=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                        --annotation 'manifest:org.opencontainers.image.source=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                        --annotation 'manifest:org.opencontainers.image.documentation=https://${GIT_FQDN}/${PROJECT_ORG}/${INTERNAL_NAME}' \\
                        --annotation 'manifest:org.opencontainers.image.version=${VERSION}' \\
                        --annotation 'manifest:org.opencontainers.image.schema-version=${VERSION}' \\
                        --annotation 'manifest:org.opencontainers.image.vcs-type=Git' \\
                        --annotation 'manifest:com.github.containers.toolbox=false' \\
                        --annotation 'manifest:maintainer=${PROJECT_ORG}' \\
                        -t '${REGISTRY}:devel' --push .
                """
                sh "sh scripts/check-image.sh '${REGISTRY}:devel'"
            }
        }
    }

    post {
        always {
            cleanWs()
        }
    }
}
