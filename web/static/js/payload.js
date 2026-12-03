        function parseComponentConfig(compData) {
            return {
                workloadType: compData.workloadType || 'Deployment',
                schedule: compData.schedule || '',
                replicas: compData.replicas !== undefined ? compData.replicas : 1,
                image: {
                    repository: (compData.image && compData.image.repository) || '',
                    tag: (compData.image && compData.image.tag) || ''
                },
                service: {
                    ports: (compData.service && compData.service.ports) ? compData.service.ports : {
                        http: {
                            port: (compData.service && compData.service.port) || 8080,
                            protocol: 'TCP'
                        }
                    }
                },
                config: compData.config || { env: {}, files: {} },
                resources: compData.resources,
                scheduling: compData.scheduling,
                probes: compData.probes,
                instrumentation: compData.instrumentation,
                command: compData.command,
                args: compData.args,
                podSecurityContext: compData.podSecurityContext,
                securityContext: compData.securityContext,
                lifecycle: compData.lifecycle,
                hostAliases: compData.hostAliases,
                topologySpreadConstraints: compData.topologySpreadConstraints,
                priorityClassName: compData.priorityClassName,
                terminationGracePeriodSeconds: compData.terminationGracePeriodSeconds,
                autoscaling: compData.autoscaling,
                secrets: compData.secrets || { env: {}, files: {} },
                connectsTo: compData.connectsTo || [],
                runtime: compData.runtime || '',
                persistence: {
                    enabled: !!(compData.persistence && compData.persistence.enabled),
                    ephemeral: !!(compData.persistence && compData.persistence.ephemeral),
                    mountPath: (compData.persistence && compData.persistence.mountPath) || '/var/lib/data',
                    storageRequest: (compData.persistence && compData.persistence.storageRequest) || '1Gi',
                    accessMode: (compData.persistence && compData.persistence.accessMode) || '',
                    storageClass: (compData.persistence && compData.persistence.storageClass) || ''
                },
                initContainers: compData.initContainers || {},
                extraContainers: compData.extraContainers || {},
                vso: {
                    enabled: !!(compData.vso && compData.vso.enabled)
                },
                route: {
                    path: (compData.route && compData.route.path) || '',
                    default: {
                        enabled: !!(compData.route && compData.route.default && compData.route.default.enabled),
                        host: (compData.route && compData.route.default && compData.route.default.host) || ''
                    },
                    internal: {
                        enabled: !!(compData.route && compData.route.internal && compData.route.internal.enabled),
                        host: (compData.route && compData.route.internal && compData.route.internal.host) || ''
                    },
                    external: {
                        enabled: !!(compData.route && compData.route.external && compData.route.external.enabled),
                        host: (compData.route && compData.route.external && compData.route.external.host) || ''
                    },
                    additional: (compData.route && compData.route.additional) || {}
                },
                hpa: compData.hpa || {
                    enabled: false,
                    minReplicas: 1,
                    maxReplicas: 2,
                    metrics: [
                        {
                            type: 'Resource',
                            resource: {
                                name: 'memory',
                                target: {
                                    type: 'Utilization',
                                    averageUtilization: 180
                                }
                            }
                        }
                    ],
                    behavior: {
                        scaleDown: { stabilizationWindowSeconds: 120 },
                        scaleUp: {
                            stabilizationWindowSeconds: 0,
                            policies: [
                                {
                                    type: 'Percent',
                                    value: 100,
                                    periodSeconds: 15
                                }
                            ]
                        }
                    }
                }
            };
        }

        function createDefaultComponentConfig(name, type) {
            const chartNameVal = document.getElementById('chartName').value.trim() || 'chart-model';
            const hostPrefix = `${chartNameVal}-${name}`;
            const isFrontend = type === 'app' || type === 'frontend' || type === 'web';
            const suffix = isFrontend ? 'app' : 'api';
            return {
                workloadType: 'Deployment',
                schedule: '',
                replicas: isFrontend ? 0 : 2,
                image: {
                    repository: `tjpa-registry-quay-quay-enterprise.apps.ocp-hub.i.tj.pa.gov.br/tjpa/${chartNameVal}-${suffix}`,
                    tag: 'latest'
                },
                service: {
                    ports: {
                        http: {
                            port: 8080,
                            protocol: 'TCP'
                        }
                    }
                },
                config: { env: {}, files: {} },
                secrets: { env: {}, files: {} },
                instrumentation: { enabled: false },
                connectsTo: [],
                runtime: '',
                persistence: { enabled: false, mountPath: '/var/lib/data' },
                initContainers: {},
                extraContainers: {},
                vso: { enabled: false },
                route: {
                    path: '',
                    default: { enabled: true, host: `${hostPrefix}${window.ENV?.DefaultDomain || '{{DEFAULT_DOMAIN}}'}` },
                    internal: { enabled: false, host: `${hostPrefix}${window.ENV?.InternalDomain || '{{INTERNAL_DOMAIN}}'}` },
                    external: { enabled: false, host: `${hostPrefix}${window.ENV?.ExternalDomain || '{{EXTERNAL_DOMAIN}}'}` },
                    additional: {}
                },
                autoscaling: {
                    enabled: false,
                    engine: "",
                    keda: {
                        minReplicas: 3,
                        maxReplicas: 20,
                        pollingInterval: 30,
                        cooldownPeriod: 300,
                        triggers: [
                            {
                                type: 'rabbitmq',
                                metadata: {
                                    queueName: 'jurisprudencia.celery.knowledge',
                                    queueLength: '200'
                                }
                            }
                        ],
                        triggerAuth: {
                            secretTargetRef: [
                                {
                                    parameter: 'host',
                                    name: 'iande-global-secret',
                                    key: 'JURISPRUDENCIA_RABBITMQ_URL'
                                }
                            ]
                        }
                    },
                    hpa: {
                        minReplicas: 1,
                        maxReplicas: 2,
                        metrics: [
                            { type: 'Resource', resource: { name: 'memory', target: { type: 'Utilization', averageUtilization: 180 } } }
                        ],
                        behavior: {
                            scaleDown: { stabilizationWindowSeconds: 120 },
                            scaleUp: { stabilizationWindowSeconds: 0, policies: [ { type: 'Percent', value: 100, periodSeconds: 15 } ] }
                        }
                    }
                }
            };
        }

        // Combine inputs and return JSON payload
        function buildPayload() {
            saveActiveComponentState();

            const selectedSubcomponents = [];
            document.querySelectorAll('input[name="subcomponent"]:checked').forEach(cb => {
                selectedSubcomponents.push(cb.value);
            });

            const deploys = {};
            const cronJobs = {};
            Object.entries(components).forEach(([name, comp]) => {
                if (comp.workloadType === 'CronJob') {
                    cronJobs[name] = comp;
                } else {
                    deploys[name] = comp;
                }
            });
            const useCentralEl = document.getElementById('optUseCentralChart');
            const payload = {
                chartName: document.getElementById('chartName').value || 'chart-model',
                devRepoUrl: document.getElementById('devRepoUrl').value || `https://${window.ENV?.DevRepo || '{{DEV_REPO}}'}/devops/my-app.git`,
                useCentralChart: useCentralEl ? useCentralEl.checked : true,
                globalConfig: globalConfig,
                globalSecret: globalSecret,
                deployments: deploys,
                cronJobs: cronJobs,
                subcomponents: selectedSubcomponents
            };
            return payload;
        }

