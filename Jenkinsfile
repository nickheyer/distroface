@Library('buildStatus')_

def buildNumber = env.BUILD_NUMBER as int
def urlEncode = { e -> URLEncoder.encode(e, "UTF-8") }

pipeline {
    agent none
    options {
        timestamps()
    }
    stages {
      stage('Init Env') {
        agent { label 'docker' }
        steps {
            script {
                env.setProperty('HOST_UID', sh(returnStdout: true, script: 'id -u').trim())
                buildStatus "INPROGRESS"

                writeJSON file: 'metadata.json', json: ['GIT_BRANCH': env.GIT_BRANCH, 'GIT_COMMIT': env.GIT_COMMIT]
                archiveArtifacts artifacts: 'metadata.json'
            }
        }
        post {
            cleanup {
                cleanWs()
            }
        }
      }
      stage('our-api') {
        parallel {
            stage('Test') {
                agent {
                  docker {
                    image "someinternalregistry.com/atestrunnerenvimage:${env.HOST_UID}"
                    args """\
                    --mount source=\$HOME/.ssh/id_rsa,target=/home/tester/.ssh/id_rsa,type=bind,readonly
                    """
                        }
                    }
                    steps {
                        sh '''
                        npm ci
                        npx eslint .
                        npm test
                    '''
                        junit checksName: 'Unit Tests', testResults: 'junit.xml', allowEmptyResults: true
                    }
                    post {
                        cleanup {
                            archiveArtifacts artifacts: '**/IntegrationTestResults_*.json', allowEmptyArchive: true
                            cleanWs()
                        }
                    }
                }
                stage('API Docs') {
                    agent {
                        docker {
                            image "someinternalregistry.com/adocbuilderimage:${env.HOST_UID}"
                            args """\
                    --mount source=\$HOME/.ssh/id_rsa,target=/home/builder/.ssh/id_rsa,type=bind,readonly
                    """
                        }
                    }
                    steps {
                        sh """
                        npm ci --omit=dev
                        cd docs
                        npm ci
                        npm run docs:check
                        npm run gendoc
                        tar czf docs.tar.gz -C dist .
                        curl -X POST -F "version=${env.SAFE_BRANCH_NAME}" -F "file=@docs.tar.gz" http://internaldocsite.com/upload
                    """
                        publishHTML([
                      allowMissing: false, alwaysLinkToLastBuild: false, keepAll: false,
                      reportDir: 'docs/dist/', reportFiles: 'index.html', reportName: 'A DOC API',
                      reportTitles: "API (${env.BRANCH_NAME.replaceAll("[^a-zA-Z0-9 ]+","_")})",
                      useWrapperFileDirectly: true
                    ])
                        archiveArtifacts artifacts: 'docs/dist/**/docs.tar.gz'
                        script {
                            currentBuild.description = """
                        <p>Documentation can be viewed here: <a
                            href="https://internaldocsite.com/${env.SAFE_BRANCH_NAME}/"
                            target="_blank"
                            style="color: #24c8db; text-decoration: none"
                            >Our site!</a></p>
                      """
                        }
                        script {
                            if (env.BRANCH_NAME == 'development' && !currentBuild.changeSets.isEmpty()) {
                                def projectPath = "Multibranch Pipelines (CI-CD)/apidocs"
                                build job: projectPath, parameters: [
                                    string(name: 'A_BRANCH_NAME', value: 'development'),
                                    string(name: 'A_BUILD_NUMBER', value: "${buildNumber}")
                                ]
                            }
                        }
                    }
                    post {
                        cleanup {
                            cleanWs()
                        }
                    }
                }
            }
        }
    }
    post {
        success {
            buildStatus "SUCCESSFUL"
        }

        unsuccessful {
            buildStatus "FAILED"
        }
    }
}
