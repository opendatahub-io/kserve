# Serving large MoE models with Wide Expert Parallelism in Red Hat OpenShift AI

## 1. About wide expert parallelism

### 1.1 What data and expert parallelism are

Many Large language Models (LLMs) do no not fit within one GPU, so their work has to be split across many.
There are several ways to slice it, and they can be combined:

- **Tensor parallelism (TP)** cuts every layer's weight matrices into pieces, one piece per
  GPU. It is dense: every layer, every step, all GPUs exchange data with all others. It
  needs NVLink-class bandwidth, so in practice it stays inside a single node.
- **Pipeline parallelism (PP)** assigns different layers to different GPUs, like an
  assembly line. Combined TP+PP is the classic way to serve a model that does not fit on
  one node.
- **Context parallelism (CP)** splits the sequence dimension of a request, and can shard
  the KV cache to reduce duplication that TP causes.
- **Data parallelism (DP)** replicates the model instead of splitting it. Each DP rank
  holds its own copy of the (attention) weights, its own KV cache, and its own request
  queue, and processes requests independently.
- **Expert parallelism (EP)** applies to Mixture-of-Experts (MoE) models. Instead of
  slicing weight matrices, whole experts are assigned to GPUs. A token is routed only to
  the GPUs holding the experts it needs, so the traffic is *sparse*.

**Wide expert parallelism** ("wide EP") is the combination: attention layers run
data-parallel (TP=1 per rank), while the MoE expert layers run expert-parallel across the
whole fleet. In model server terms, the expert (EP) world size is `EP = TP × DP` — with TP=1, the
EP group is exactly your DP group. vLLM's own documentation calls this pattern "data
parallel attention with expert parallel MoE layers" and describes external data-parallel
load balancing as "useful for a 'one-pod-per-rank' wide-EP setup in Kubernetes".

### 1.2 Scope of this document

When people say "wide EP" they sometimes mean broader combinations. For the purposes of
RHOAI support, this document covers **data parallelism + expert parallelism (DP/EP)** with
prefill/decode disaggregation. Tensor, pipeline, and context parallelism are out of scope
for this support statement (they may work — `tensor` can be set per workload — but they are
not what is being qualified here).

Two qualifications worth stating up front:

- **This support targets MoE models served at DEP > 8** — the class where a single model
  spans multiple GPU nodes and DP-aware routing is required (at 8 or fewer ranks a single
  pod can hold the whole DP group). The validated examples are Deepseek v4 pro and
  GLM 5.3; see 5.1 for selection guidance. vLLM's external data-parallel load balancing
  is supported only for MoE deployments; for dense models, independent replicas are the
  right tool.
- **DP ranks in a MoE deployment are not independent replicas.** Forward passes must stay
  aligned across the DP group, and the expert layers synchronize on every forward pass —
  idle ranks run empty "dummy" forwards so the all-to-all collectives complete. This is
  why requests must be routed *to a specific rank* rather than to any replica: every rank
  participates in every step, so load has to be spread deliberately across them.

### 1.3 Why serve this way

First, why MoE at all: a Mixture-of-Experts model swaps the single large feed-forward
block of a dense model for many smaller "expert" sub-networks plus a router that sends
each token to only a few of them (DeepSeek-class models activate roughly 8 of 256
experts per token). The result is a model with hundreds of billions of total parameters
— the capacity and knowledge of a huge model — that computes like a much smaller one,
because only a sparse fraction of those parameters is active per token. Decode speed and
cost per token behave like a ~30B-parameter model while the model itself is several
times larger. That quality-per-compute trade is why MoE has become the dominant design
for frontier open-weight models (DeepSeek, Qwen, GLM, Kimi, and others).

The catch is memory: inactive experts still have to be resident. All those weights —
often 500 GB+ at modern sizes — must sit somewhere in the fleet's GPU memory before the
first token is ever served, which is what pushes serving these models toward
distributing experts across many GPUs and nodes. The specific reasons to reach for wide
EP when doing that:

- **KV cache space.** Weights at that scale squeeze out KV cache space for long context
  and high-throughput serving. Under tensor parallelism the KV
  cache is *replicated* per TP rank — especially wasteful for models using multi-head
  latent attention (MLA), such as DeepSeek. With wide EP, attention is data-parallel, so
  there is exactly one copy of each token's KV per DP rank, and every rank holds its own
  cache and queue. N ranks means N independent caches serving N independent batches —
  effectively N times the KV cache and concurrency, without N times the GPUs' worth of
  weight sharding.
- **Fitting large MoE models into available hardware.** Because only the experts are
  sharded and the sparse dispatch/combine collectives consume much less bandwidth than
  TP's dense all-reduces, a model like DeepSeek-V3 can be served on a set of standard
  8-GPU nodes with TP=1 per rank instead of requiring a large NVLink-spanning TP group.
- **Interconnect economics.** TP's all-reduces effectively need NVLink. EP's sparse
  token-routing traffic is tolerable over RDMA fabrics (InfiniBand, RoCE), which is what
  multi-node clusters actually have between nodes.
- **Throughput and tail behavior.** More effective KV cache per GPU means larger batches
  and fewer queue-induced rejections; per-rank caches and queues also let one rank
  preemption-track load while others still have room.

For a deeper treatment, see the upstream llm-d architecture document on
[wide expert parallelism](https://github.com/llm-d/llm-d/blob/main/docs/architecture/disaggregation/wide-expert-parallelism.md).

## 2. Prerequisites

### 2.1 Platform components

Wide EP serving in RHOAI is provided by KServe's `LLMInferenceService` (the llm-d based
serving stack). Beyond the standard llm-d dependencies (KServe LLMISVC controller,
model storage access, and so on), wide EP with per-rank routing additionally requires:

- **Gateway API Inference Extension v1** — the `InferencePool` resource at
  `inference.networking.k8s.io/v1` (not only the older v1alpha2). Per-rank routing
  expresses each DP rank as a separate target port on the InferencePool, and multiple
  target ports cannot be represented by the legacy pool API. RHOAI has shipped GAIE v1
  since 3.5 GA (GAIE 1.5.0 in 3.5 GA and 3.6 EA1/EA2; 1.6.2 in 3.6 GA), so this is
  satisfied on any current RHOAI. Wide-EP with per-rank routing itself ships in
  **RHOAI 3.6**.
- **LeaderWorkerSet (LWS)** — multi-pod groups with deterministic ordinals, predictable
  DNS names, and all-or-nothing group restarts (which prevent distributed-collective
  hangs when one member dies).
- For prefill/decode disaggregation on a DisaggregatedSet (recommended, see 2.2): the LWS
  **DisaggregatedSet CRD** and the controller's **`disaggregatedSet` feature gate**
  enabled. This support is **conditional and off by default**: the platform does not
  enable the feature gate or install the DisaggregatedSet CRD out of the box. See 2.2
  for what this means in practice and how to enable it.
- For per-role autoscaling of a DisaggregatedSet: the **DisaggregatedSetRoleScaler CRD**
  (LWS v0.10.0+; the upstream llm-d guide validates against LWS v0.11.1+).

### 2.2 LeaderWorkerSet vs DisaggregatedSet

A prefill/decode service can have its two roles orchestrated two ways:

| | LeaderWorkerSet per role | DisaggregatedSet |
|---|---|---|
| Topology | One LWS per role; each replica is a leader+worker group | One DisaggregatedSet manages child LWSs, one per role per slice |
| Rollouts | Roles roll independently | Roles upgrade as one coordinated, versioned unit — prefill and decode never pair across revisions |
| Placement | Group-level (node/rack domain) | Slice-level co-location across roles on one interconnect domain, for low-latency RDMA KV transfer |
| Autoscaling | HPA per LWS (breaks on rolling updates due to revision-hashed names) | Per-role `DisaggregatedSetRoleScaler` exposing a stable `/scale` subresource; KEDA/HPA can target it, including scale-from-zero via EPP metrics |
| Routing awareness | — | Router can pin requests to a slice/revision during rollouts (`disaggregatedset-rollout-screener`) |

A DisaggregatedSet is what you want for P/D wide EP in production: the coordinated
rollout matters because a prefill and decode running mismatched revisions can corrupt the
KV-transfer contract between them, and slice co-location keeps KV transfer on fast fabric.
A service opts in with the annotation `serving.kserve.io/enable-disaggregated-set: "true"`
(the P/D presets set this for you), and the controller uses it only when the feature gate
is on, the CRD is installed, and a prefill workload exists. If the service cannot use it,
the `DisaggregatedSetUsed` condition on the service says why (`FeatureGateDisabled`,
`CRDNotInstalled`, `NoPrefillWorkload`, `RoleScalerNotInstalled`, `ReplicasMismatch`).

**State in RHOAI today:** neither the feature gate nor the DisaggregatedSet CRD is
enabled by the platform. The kserve module operator writes only the
`strictNetworkPolicy` and `monitoringNamespace` settings into the controller's `llmisvc`
configuration, and the shipped `inferenceservice-config` contains no `disaggregatedSet`
gate. Enabling it is a cluster-admin action on two pieces:

1. Install an LWS release that ships the DisaggregatedSet CRD (the upstream llm-d
   wide-EP guide validates LWS v0.11.1+ installed with DisaggregatedSet enabled).
2. Enable the gate in the `llmisvc` key of the `inferenceservice-config` ConfigMap in
   the kserve namespace:

   ```yaml
   llmisvc: |-
     {"featureGates": {"disaggregatedSet": true}}
   ```

The important caveat: **per-rank wide-EP routing does not depend on any of this.** When
the gate is off, a P/D service falls back to one LeaderWorkerSet per role — the
multi-port rank topology, routing sidecar, and InferencePool behave identically; only the
cross-role orchestration (coordinated rollouts, slice co-location, role autoscaling) is
unavailable. DisaggregatedSet is an operational enhancement, not a functional
prerequisite.

Note that moving a *running* service onto or off a DisaggregatedSet replaces its
workloads without waiting for new pods — expect a window of unavailability, announced by
a `MigratingToDisaggregatedSet` warning event.

### 2.3 RDMA networking

Wide EP does not strictly *require* RDMA — but treat it as table stakes for anything
beyond evaluation, for two reasons:

1. **The expert collectives run on every layer of every forward pass.** In EP, tokens are
   dispatched to expert ranks and combined back, every step. DeepSeek-class models route
   each token to ~8 of 256 experts, so this traffic is sparse compared to TP's all-reduce,
   but it is constant. RDMA moves it with kernel bypass and (with GPUDirect RDMA) a
   direct GPU-to-NIC path, skipping the host-memory bounce buffer that TCP sockets
   impose. On the NVIDIA multi-node path, the DeepEP kernels have **no TCP support at
   all** — RDMA is a hard requirement there.
2. **Prefill/decode KV transfer rides the same fabric.** NIXL (the KV transfer layer)
   does fall back to TCP, but upstream documentation is explicit that TCP "is not
   efficient and should only be used for testing and development."

Practical requirements:

- **RDMA-capable NICs** (InfiniBand or RoCE) on every serving node, with the
  `nvidia-peermem`/GPUDirect stack functional for GPU-direct transfers.
- **Full-mesh NIC connectivity between pods**: every NIC on a host must be able to reach
  every NIC on all other hosts. Rail-only designs (where NIC 3 on node A can only talk to
  NIC 3 on node B) will fail the wide-EP collectives.
- On OpenShift, RDMA is typically delivered with **SR-IOV** (SR-IOV Network Operator) plus
  a RDMA-capable CNI; worker pods request the SR-IOV resource and carry a
  `k8s.v1.cni.cncf.io/networks` annotation attaching them to the network. The
  `SriovNetworkNodePolicy` must set `isRdma: true`. For a concrete (cluster-specific)
  example, see `network-roce.yaml` in the kserve repo's
  `docs/samples/llmisvc/dp-ep/deepseek-r1-gpu-rdma-roce/` directory, and the upstream
  llm-d wide-EP guide's OpenShift overlay, which wires eight SR-IOV attachments per pod
  and requests `rdma/roce_gdr` resources.
- MTU 9000 (jumbo frames) on the RDMA network is recommended.
- vLLM engine images with DeepEP require NCCL ≥ 2.30.4 for the `deepep_v2` all-to-all
  backend, and gdrcopy installed on the node for disaggregated serving.

A note on **all-to-all backends**: vLLM selects the MoE dispatch/combine kernels via
`--all2all-backend` (or the `VLLM_ALL2ALL_BACKEND` environment variable). Common choices
are `deepep_high_throughput` (best for prefill/batch), `deepep_low_latency` (best for
decode, CUDA-graph compatible), and `naive`/`allgather_reducescatter` (portable fallback,
works without DeepEP/RDMA and is a reasonable way to function-test on clusters without
an RDMA fabric).

## 3. How it works and configuration

### 3.1 Topology: how `parallelism` maps to pods and ranks

You describe wide EP on an `LLMInferenceService` with the `parallelism` block:

```yaml
parallelism:
  data: 16        # total data-parallel ranks for this workload
  dataLocal: 8    # ranks co-located in each pod
  tensor: 1       # TP per rank (1 for wide EP)
  expert: true    # shard MoE experts across the DP group (--enable-expert-parallel)
```

- The controller creates `data / dataLocal` worker pods per role, each an LWS group
  member with `dataLocal` GPUs (one per rank).
- Rank numbering is deterministic: the pod at worker index *i* runs ranks
  `i × dataLocal` through `(i+1) × dataLocal − 1` (passed to vLLM as
  `--data-parallel-start-rank`).
- The controller derives the full set of vLLM flags from the spec — you do not pass
  `--data-parallel-*` flags yourself. Per pod, vLLM launches one external-LB API server
  per local rank (`--data-parallel-multi-port-external-lb`), coordinated by a node-local
  supervisor (port 8208), with the group's RPC port (default 5555, overridable via
  `parallelism.dataRPCPort`) and the leader's address.
- With `expert: true`, MoE layers form an EP group of size `data × tensor` across the
  whole workload; attention stays replicated per rank.

### 3.2 Routing: how traffic reaches the right rank

This is the heart of RHOAI's wide-EP support. Because DP ranks in a MoE deployment
participate in every forward pass together, the router must spread requests *across
ranks*, not just across pods:

- Each DP rank serves HTTP on its own port, `8000 + rank`. In a P/D service, prefill
  ranks serve on 8000+rank directly; decode pods run an **llm-d routing sidecar** that
  listens on 8000+rank and forwards to the vLLM engine on 8200+rank (the sidecar also
  brokers prefill/decode interaction and KV-transfer metadata).
- The **InferencePool lists every rank port** (`targetPorts: 8000..8000+dataLocal−1`),
  and the scheduler (EPP) treats each `podIP:port` pair as an individual endpoint — it
  picks a rank, not just a pod. Without the full port list, only rank 0 would receive
  traffic.
- Per-rank routing is opt-in via `spec.baseRefs` referencing the shipped multi-port
  presets (see the example below). These presets replace the default single-port
  data-parallel topology, and the InferencePool they produce requires the v1 API.
  Per-rank routing supports at most **8 local ranks** (`dataLocal ≤ 8`), matching the
  InferencePool v1 target-port limit; misconfigurations surface as a
  `DataParallelRoutingInvalid` condition on the service.
- Rank selection uses the scheduler's scorers (prefix-cache, queue depth, active
  requests), so requests preferentially land on ranks that already hold the prompt's
  prefix in KV cache or have the most headroom.

### 3.3 Worked example: prefill/decode wide EP

The following is the shape of a P/D wide-EP service using per-rank routing: 2 decode pods
and 2 prefill pods, 8 GPUs each (one per rank), DP 16 / EP 16 per role. Model weights come
from a PVC; the RDMA network is attached via SR-IOV.

```yaml
apiVersion: serving.kserve.io/v1alpha2
kind: LLMInferenceService
metadata:
  name: deepseek-r1-wide-ep
  annotations:
    k8s.v1.cni.cncf.io/networks: roce-net     # SR-IOV/RDMA attachment (cluster-specific name)
spec:
  model:
    name: deepseek-ai/DeepSeek-R1-0528
    uri: pvc://deepseek-r1-pvc
  baseRefs:
    # Opt in to per-rank (multi-port) routing. These replace the default
    # single-port data-parallel presets and request a DisaggregatedSet.
    - name: kserve-config-llm-prefill-worker-data-parallel-multi-port
    - name: kserve-config-llm-decode-worker-data-parallel-multi-port
  replicas: 1
  parallelism:                 # decode role
    data: 16
    dataLocal: 8
    tensor: 1
    expert: true
  prefill:
    parallelism:               # prefill role
      data: 16
      dataLocal: 8
      tensor: 1
      expert: true
  router:
    scheduler: {}              # managed EPP + InferencePool
    route: {}
    gateway: {}
  template:                    # leader/decode pod
    containers:
      - name: main
        env:
          - name: VLLM_LOGGING_LEVEL
            value: INFO
          - name: KSERVE_INFER_ROCE
            value: "true"      # auto-detect RoCE HCAs; sets NCCL/NVSHMEM/UCX vars
          - name: VLLM_ALL2ALL_BACKEND
            value: deepep_high_throughput
          - name: VLLM_ADDITIONAL_ARGS
            value: >-
              --gpu-memory-utilization 0.95
              --max-model-len 32768
        resources:
          limits:
            nvidia.com/gpu: "8"
            rdma/roce_gdr: "1"   # SR-IOV resource name from your SriovNetworkNodePolicy
            memory: 512Gi
            cpu: "128"
  worker:                       # worker pods mirror the leader
    containers:
      - name: main
        env:
          - name: VLLM_LOGGING_LEVEL
            value: INFO
          - name: KSERVE_INFER_ROCE
            value: "true"
          - name: VLLM_ALL2ALL_BACKEND
            value: deepep_high_throughput
          - name: VLLM_ADDITIONAL_ARGS
            value: >-
              --gpu-memory-utilization 0.95
              --max-model-len 32768
        resources:
          limits:
            nvidia.com/gpu: "8"
            rdma/roce_gdr: "1"
            memory: 512Gi
            cpu: "128"
```

Notes on the example:

- **KV transfer is automatic.** In a P/D topology the decode preset injects
  `--kv-transfer-config '{"kv_connector":"NixlConnector","kv_role":"kv_consumer"}'` (and
  prefill the `kv_producer` counterpart) whenever NIXL is available in the image — you do
  not need to set it yourself. Supplying your own `--kv-transfer-config` via
  `VLLM_ADDITIONAL_ARGS` overrides the injection.
- The `data`/`dataLocal` split is a placement decision: `dataLocal: 8` on 8-GPU nodes
  keeps a whole pod on one node (NVLink for intra-pod traffic, RDMA between pods).
- Startup of very large models is slow — expect long initial delays before pods report
  ready, and size probes accordingly.

### 3.4 vLLM arguments you may tune

The controller sets the structural flags (`--data-parallel-size`,
`--data-parallel-size-local`, `--data-parallel-start-rank`,
`--data-parallel-multi-port-external-lb`, `--data-parallel-rpc-port`,
`--enable-expert-parallel`, `--tensor-parallel-size`, `--kv-transfer-config` for P/D).
Everything else reaches `vllm serve` through `VLLM_ADDITIONAL_ARGS`. The arguments most
relevant to DP/EP serving:

| Argument | Default | What it does / when to touch it |
|---|---|---|
| `--enable-expert-parallel` | off | Use expert parallelism for MoE layers instead of TP. Set for you by `expert: true`. |
| `--data-parallel-size` | 1 | Total DP ranks. Derived from `parallelism.data`. |
| `--data-parallel-size-local` | 1 | Ranks per node; must be 1 per rank in external-LB mode (supervisor launches one API server per rank). Derived from `dataLocal`. |
| `--data-parallel-start-rank` | — | First rank this node owns; equals cumulative local sizes of previous nodes. Derived from the LWS worker index. |
| `--data-parallel-rpc-port` | 29550 | ZMQ/RPC port the DP coordinator uses to keep ranks aligned. KServe defaults it to 5555; override via `parallelism.dataRPCPort`. |
| `--tensor-parallel-size` | 1 | TP within a DP group; wide EP keeps this at 1. Raising it shards attention (and replicates KV) — usually what you are avoiding. |
| `--pipeline-parallel-size` | 1 | Layer-wise split; orthogonal to wide EP and out of scope here. |
| `--all2all-backend` | auto | MoE dispatch/combine kernels: `deepep_high_throughput` (prefill/batch), `deepep_low_latency` (decode), `allgather_reducescatter`/`naive` (portable, no DeepEP). |
| `--gpu-memory-utilization` | 0.92 | Fraction of GPU memory for the engine — **per rank**. With 8 ranks/GPUs per node, each rank's budget is its own GPU. |
| `--max-model-len` | model max | Context length; the single biggest lever on KV cache footprint per rank. |
| `--max-num-seqs` | 256 | Concurrent sequences **per DP rank** (each rank has its own scheduler and cache). |
| `--kv-cache-dtype` | auto | FP8 KV halves KV memory per token, roughly doubling capacity per rank. |
| `--enable-prefix-caching` | on (v1) | Per-rank prefix caches; interacts with routing (see 4.3). |
| `--kv-transfer-config` | — | P/D KV transfer and KV offloading configuration. Normally generated for you. |
| `--enable-eplb` | off | Expert load balancing across EP ranks; requires `(num_routed_experts + num_redundant_experts)` divisible by the EP world size. |
| `--enable-dbo` | off | Dual-batch overlap: overlaps all-to-all communication with compute; recommended for throughput. |

Full reference: [vLLM serve CLI](https://docs.vllm.ai/en/latest/cli/serve/),
[data parallel deployment](https://docs.vllm.ai/en/latest/serving/data_parallel_deployment/),
[expert parallel deployment](https://docs.vllm.ai/en/latest/serving/expert_parallel_deployment/).

## 4. Using wide EP with other features

Wide EP is rarely deployed alone. These are the combinations that matter, roughly ordered
by how often they are used together.

### 4.1 Prefill/decode disaggregation

**Usual companion.** Wide EP exists to serve very large MoE models, and today's large
MoEs are predominantly reasoning models: they generate long outputs, so decode dominates
and the prefill/decode split pays off. The two features are also mechanically natural
together — the multi-port presets are built for P/D, with the routing sidecar brokering
prefill selection and KV transfer between the roles. Not every wide-EP deployment is P/D
(regime-dependent: short-output workloads may not benefit from disaggregation), but it is
the common case for the model class that motivates wide EP.

What P/D adds on top of wide EP:

- **Role specialization.** Prefill is compute-bound; decode is memory-bandwidth-bound.
  They can use different all-to-all backends (`deepep_high_throughput` vs
  `deepep_low_latency`), different `--gpu-memory-utilization`, even different TP per role
  (with care: mismatched TP ratios between producer and consumer carry known
  NixlConnector limitations).
- **No pipeline bubbles / head-of-line blocking.** Long prefills do not stall decodes.
- **KV transfer over RDMA** from prefill rank to decode rank (NixlConnector), instead of
  the decode rank recomputing prefill work.

### 4.2 KV cache offloading

KV cache offloading cascades evicted KV blocks to cheaper tiers (GPU → CPU RAM → disk),
which pairs naturally with wide EP's goal of maximizing effective KV cache. The
interaction points to know:

- **The `cpu` tier sizes one engine, and a data-parallel pod runs `dataLocal` engines.**
  A pod with `dataLocal: 8` and a `10Gi` CPU tier maps eight 10Gi offload files in
  `/dev/shm`. Plan `/dev/shm` and the container memory limit accordingly:
  `limits.memory > working set + kvCacheOffloading.cpu × dataLocal + headroom`. An
  undersized memory limit does not fail at startup — it surfaces later as an OOMKill.
- `/dev/shm` is auto-sized by the presets (the declared tier plus ~20%, on top of the 8Gi
  the DP presets already reserve for NCCL). Declaring your own `dshm` volume disables
  auto-sizing — then the value you write is used exactly as written.
- Secondary tiers (`pvc.ref` on shared CephFS/ODF, `pvc.spec` for per-pod ephemeral PVCs
  on local NVMe, `emptyDir`) stack after the CPU tier; PVC-backed tiers automatically
  get a `pvc-evictor`.
- **Combining offloading with P/D KV transfer.** vLLM supports running multiple KV
  connectors through `MultiConnector`, with each child carrying its own role and
  settings:

  ```json
  --kv-transfer-config '{
    "kv_connector": "MultiConnector",
    "kv_connector_extra_config": {
      "connectors": [
        {"kv_connector": "NixlConnector", "kv_role": "kv_consumer"},
        {"kv_connector": "OffloadingConnector", "kv_role": "kv_both",
         "kv_connector_extra_config": {"spec_name": "CPUOffloadingSpec", "cpu_bytes_to_use": 10737418240}}
      ]
    }
  }'
  ```

  However, the two features are **not auto-composed by KServe today**: the controller
  generates the offloading configuration into the same `--kv-transfer-config` slot the
  preset uses for P/D KV transfer, and the preset only auto-injects `NixlConnector` when
  that slot is empty. Configured through `kvCacheOffloading`, offloading therefore
  replaces (not chains with) the P/D connector. To run both, supply the full
  `MultiConnector` configuration yourself via `VLLM_ADDITIONAL_ARGS` — this combination
  is not yet preset-managed or qualified, so validate it before relying on it in
  production.

### 4.3 Prefix caching and KV-cache-aware routing

Each DP rank keeps an independent prefix cache, so *which* rank a prompt lands on
determines whether its prefix is already cached. This is why the scheduler's
prefix-cache scorers matter more under wide EP: they steer each request toward the rank
that already holds its prefix (or the least-loaded one), and the precise-prefix
KV-cache-routing capability extends this to fine-grained prefix matching. Requests that
share long system prompts benefit most; workloads with uniformly unique prompts see less.

### 4.4 LoRA adapters

LoRA serving composes with wide EP; the scheduler injects a LoRA-affinity scorer so
requests for the same adapter prefer endpoints that have it loaded. Note that LoRA
support excludes some MoE kernel backends (the flashinfer NVLink all-to-all paths), which
matters mainly for single-node NVLink deployments.

### 4.5 Autoscaling

- **Static replica changes** (`replicas` per role) are the simple lever; roles saturate
  independently, so scale the saturated one.
- On a DisaggregatedSet, per-role autoscaling goes through the
  **DisaggregatedSetRoleScaler** (stable `/scale` subresource that survives rollouts);
  KEDA can drive zero-to-one from EPP queue metrics and hand off to HPA for one-to-N.
  External per-role scaling currently requires a single slice.
- Remember the DP group constraint: ranks synchronize every step, so scaling a role
  changes its DP group composition and triggers a coordinated rollout of that role, not
  an incremental pod add.

## 5. Recommendations and troubleshooting

### 5.1 Model selection

Support for a model falls into three tiers, and it is worth keeping them apart:

1. **RHOAI-validated** — the topologies qualified for this support through QE
   (RHAIRFE-2697): Deepseek v4 pro and GLM 5.3.
2. **Upstream-recommended for DEP** — models whose vLLM serving recipes explicitly
   recommend data + expert parallel, usually for throughput, kernel optimization, or
   because tensor parallel is incompatible with their quantization layout.
3. **DEP-capable** — the broader catalog (dozens of MoE recipes reference DEP
   strategies) where DEP works but is not established as the fastest option.

One caution when reading upstream material: a recipe's *default* strategy is usually
TP or TP+EP, but default does not mean fastest — model-specific guidance and measured
benchmarks routinely recommend DEP for maximum throughput even when the default is
something else. Attention architecture also matters (MLA, GQA, and sparse-attention
models have different communication and KV-cache characteristics), so recommendations
are checkpoint-specific, not family-wide.

Models with concrete DEP recommendations, from the
[vLLM recipes catalog](https://github.com/vllm-project/recipes):

| Model | Documented DEP configuration | Why DEP |
|---|---|---|
| **Deepseek v4 pro** | DP8 + EP8 | RHOAI-validated topology; recommended on B300/H200 and across two GB200 trays; high-concurrency DEP benchmarks published |
| **GLM 5.3** | — | RHOAI-validated topology |
| DeepSeek-R1 / R1-0528 | DP8 + EP8 | Established throughput configuration on H200 |
| DeepSeek-V3 / V3.2 / V3.2-Exp | DP8 + EP8 (TP1) | Kernels primarily optimized for TP1; TP8 conflicts with FlashMLA-Sparse |
| Qwen3.5-397B-A17B | DP8 + EP8 (DP4 + EP4 on GB200) | Explicit maximum-throughput recipe, text and multimodal |
| Qwen3.5-122B-A10B | DP4 + EP4 | Throughput-focused FP8 configuration |
| Qwen3-Coder-480B-A35B | DP8 + EP8 | TP8 conflicts with FP8 expert block dimensions — DEP is not just faster here, TP8 fails |
| Step-3.5-Flash | DP4 + EP4 | FP8 TP4 incompatible with expert block dimensions |
| Kimi-K2-Instruct | DP16 + EP16 | Documented multi-node option |
| Beam-1.0-501B-A23B | DP4/DP8 + EP | High-concurrency, prefill-heavy NVFP4 path with FlashInfer MegaMoE |

When DEP is the wrong choice:

- **Dense models** have no experts to parallelize — use plain replicas.
- **Models that fit comfortably with TP inside one node** — TP's NVLink communication
  beats EP's cross-node traffic at small scale.
- **Models with better-suited topology mixes** — for example kimi-k3, whose recommended
  topology is TP=8 + PP=2.
- Many DEP-capable models (MiniMax M2/M3 series, GLM-4.x, Qwen3 MoE/VL, GPT-OSS,
  Llama-4-Scout) have TP+EP or TP4+EP as their competitive configuration — compare on
  your hardware before committing.

How to tell whether a *workload* (not just the model) benefits: wide EP pays off under
high concurrency and long decode phases — agentic and reasoning sessions are the
canonical pattern. Short-output, low-concurrency serving of the same models may be
simpler and cheaper on a smaller topology; see 5.2 for the latency-versus-throughput
trade-off.

### 5.2 Latency-optimized versus throughput-optimized configurations

DEP is a **throughput-oriented** topology. It pays off under concurrency: many
simultaneous requests fill the per-rank KV caches and batches, amortizing the
coordination cost. For latency-sensitive serving — where the metric is time-to-first-token
and per-token latency at low concurrency rather than tokens-per-second at high load — the
picture inverts, for two reasons:

- DP ranks in a MoE deployment must stay aligned every step (idle ranks run dummy
  forwards; the group syncs on every pass), and the expert all-to-all crosses nodes over
  RDMA on every layer. Small decode batches do not amortize that coordination.
- At low concurrency, KV-cache capacity — DEP's main benefit — is not the constraint, so
  what matters is per-step communication distance, and intra-node NVLink (tensor
  parallel) beats inter-node RDMA.

The pattern this produces in practice is visible in the upstream llm-d model guides: the
latency-optimized Deepseek v4 profile runs prefill as DEP8 but decode as TP=8 with EP
(tensor + expert parallel, "TEP"), while the throughput profiles run both roles as DEP
with tuned prefill:decode ratios (`2P(DEP8):1D(DEP16)` balanced, `3P(DEP8):1D(DEP16)`
high-throughput). Prefill stays DEP even in the latency profile because prefill is
compute-bound and amortizes the coordination; decode — where the latency/throughput
trade-off is actually decided — is the role that switches.

Because `parallelism` is set per workload in an `LLMInferenceService`, the same mixed
topology is expressible: keep prefill data-parallel with expert parallelism, and give the
decode workload `tensor: 8` instead. Note that per-rank (multi-port) routing applies to
data-parallel roles; a tensor-parallel decode role serves through the standard
single-port preset.

This is general guidance that holds in most cases, not a rule — the crossover point
between the profiles depends on the model, hardware, and concurrency, and the right way
to pick is to benchmark both profiles against your traffic. (The upstream guides ship
named profiles — low-latency, balanced, high-throughput — precisely so the two ends of
the curve can be compared on identical hardware.)

### 5.3 Sizing guidance

- Prefer `dataLocal` equal to the GPUs per node (8 on 8-GPU nodes): intra-pod traffic
  stays on NVLink/PCIe, inter-pod goes over RDMA. `dataLocal ≤ 8` is also the hard cap
  for per-rank routing.
- `--gpu-memory-utilization` is per rank (per GPU). 0.90–0.95 is typical; higher leaves
  less headroom for all-to-all workspace and CUDA graphs.
- Total concurrent sequences = `data × max-num-seqs` (per-rank setting). Queue caps apply
  per API server.
- `VLLM_MOE_DP_CHUNK_SIZE` (default 256) bounds the token quantum dispatched per DP rank;
  reducing it reduces VRAM requirements at some throughput cost.
- Big-model pods take a long time to become ready (weight loading + CUDA graph capture).
  Expect minutes to tens of minutes; do not mistake slow startup for a hang.

### 5.4 Troubleshooting

One framing note before the specifics: wide EP does not degrade — it fails. If the DP
group loses a member or the fabric breaks the collectives, requests fail outright rather
than slowing down, so troubleshooting is about finding which piece is down, not measuring
how far performance has slipped.

**Start with the service conditions.** `DataParallelRoutingInvalid` covers per-rank
routing misconfigurations (more than 8 local ranks, conflicting preset replacements, a
per-rank config without a data-parallel worker). `DisaggregatedSetUsed` explains why a
requested DisaggregatedSet is not in use (see 2.2 for reasons). `InferencePool` readiness
fails if the gateway cannot accept the v1 multi-port pool.

| Symptom | Likely cause | What to check |
|---|---|---|
| One rank hot, siblings idle | Requests not spreading across ranks | InferencePool `targetPorts` lists all rank ports (8000..8000+dataLocal−1); EPP scheduler-attempt metrics per port; are all ranks ready? |
| Workers never become ready | RDMA fabric unreachable or misconfigured | DeepEP failures appear in startup logs, not metrics. Verify full-mesh NIC connectivity (not rail-only), `isRdma: true` on the SR-IOV policy, MTU, NCCL ≥ 2.30.4, `GLOO_SOCKET_IFNAME=eth0` on IB to avoid init hangs, `ulimit -l` unlimited ("cannot register cq buf" errors). |
| High TTFT with healthy engines | P/D KV transfer slow or failing | `vllm:nixl_xfer_time_seconds`, `vllm:nixl_num_failed_transfers`; is the fabric actually RDMA (NIXL falls back to TCP)? |
| Decode recomputing prefill | KV transfer not engaged | Is NIXL importable in the image? Did you override `--kv-transfer-config`? Check decode logs for the NixlConnector injection line. |
| OOMKill after running fine | KV offload tier × `dataLocal` exceeds memory limit, or KV cache growth | See 4.2 sizing formula; check per-rank `vllm:kv_cache_usage_perc`. |
| Rollout stuck / requests failing during update | Revision gating holding requests | Revision-gating EPP metrics; DisaggregatedSet rollout screener config. |

**Where to look:**

- Per-rank vLLM metrics are exposed per rank (Prometheus target labels like
  `endpoint=rank0..rank7`): `vllm:num_requests_running`, `vllm:kv_cache_usage_perc`,
  `vllm:request_success_total`. Fewer endpoints than `dataLocal` means a rank's API
  server is not up.
- EPP metrics: scheduler attempts by port (`llm_d_epp_scheduler_attempts_total`) show
  whether the router is actually spreading load across rank ports.
- Set `KSERVE_INFER_ROCE=true` to have the worker entrypoint auto-detect RoCE HCAs and
  GID indexes and export matching `NCCL_IB_HCA`, `NVSHMEM_HCA_LIST`, and `UCX_NET_DEVICES`
  — mis-selected interfaces are a common multi-node failure. `NCCL_DEBUG=INFO` (or WARN)
  confirms whether transfers go `NET/IB/GDRDMA` rather than `NET/Socket`.
- A quick functional check: send a batch of requests with *distinct, non-overlapping*
  prompts (so prefix-cache affinity does not pin them) and confirm
  `vllm:request_success_total` increments on every rank.

**Known upstream limitations:**

- NixlConnector has known issues around TP-ratio direction and stale agent caching after
  prefill pod restarts.
- Expert dispatch/combine kernels (DeepEP) emit no Prometheus metrics; fabric problems
  only surface in startup logs.
- Per-rank routing requires the InferencePool v1 API and caps at 8 local ranks.
