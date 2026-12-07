# M8 AWS EKS runbook

See docs/M8.md for the full ordered workflow, budget/state/IAM configuration, image publishing, add-on setup, benchmarking, and teardown.

The GPU InferenceService sample uses the gpu.nvidia.com DeviceClass created by the pinned NVIDIA DRA chart. Replace the placeholder vLLM image with a pinned image compatible with the chosen model, EKS version, and GPU driver. Keep the service in the configured m8 namespace so its default service account matches the narrow workload identity role. Do not install the NVIDIA device plugin on the same GPU nodes as DRA.

After the cluster is healthy, publish the operator/preloader images and run bash infra/scripts/install-addons.sh with a verified kube-prometheus-stack version. Check GPU/DRA driver pods, the gpu.nvidia.com DeviceClass, node allocatable devices, endpoint picker, platform chart, and InferenceService AcceleratorApplied status before the benchmark. The helper scripts never apply Terraform; Terraform apply remains an explicit reviewed step.

For the paired GPU benchmark, also publish the gateway image and run infra/scripts/install-m8-gateway.sh after the sample is Ready and PriorityApplied. This adds an internal gateway Service, a separate Redis instance, a batch objective on the same llm-d pool, and a namespaced Role for the gateway's backend health checks. The benchmark compares requests sent directly to the model Service with requests authenticated by the Go gateway and forwarded through the llm-d proxy. See docs/M8.md for credential setup, endpoint forwarding, and suite options.
