import inspect
import json
import os
import shlex
from pathlib import Path
from typing import Any

from harbor.agents.agent_auth_resolution import ModelConnectionSpec, ProviderAccess
from harbor.agents.capabilities import AgentCapabilities
from harbor.agents.installed.base import BaseInstalledAgent, with_prompt_template
from harbor.environments.base import BaseEnvironment
from harbor.models.agent.context import AgentContext
from harbor.models.model_api_format import ModelApiFormat

DIST_DIR = Path(
    os.environ.get(
        "MASS_BENCH_DIST",
        "/home/mingyi.li/go/src/github.com/imalimin/mass/dist",
    )
)

_OPENAI_RESPONSES_FORMAT = getattr(ModelApiFormat, "OPENAI_RESPONSES", None)
_SUPPORTED_API_FORMATS = [ModelApiFormat.OPENAI_CHAT_COMPLETIONS]
if _OPENAI_RESPONSES_FORMAT is not None:
    _SUPPORTED_API_FORMATS.append(_OPENAI_RESPONSES_FORMAT)


def _parent_accepts_kwarg(name: str) -> bool:
    sig = inspect.signature(BaseInstalledAgent.__init__)
    if name in sig.parameters:
        return True
    return any(
        p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values()
    )


class MassBenchAgent(BaseInstalledAgent):
    capabilities = AgentCapabilities(base_url=True, reasoning_effort=True)
    MODEL_CONNECTION = ModelConnectionSpec(
        default_provider="openai",
        agent_provider_access=ProviderAccess(
            api_key_candidate_names=["MASS_API_KEY", "OPENAI_API_KEY"],
            base_url_candidate_names=["MASS_BASE_URL", "OPENAI_BASE_URL"],
        ),
        supported_api_formats=_SUPPORTED_API_FORMATS,
        default_api_format_by_provider={
            "default": ModelApiFormat.OPENAI_CHAT_COMPLETIONS,
        },
        api_key_destination_names={"default": "MASS_API_KEY"},
        base_url_destination_names={"default": "MASS_BASE_URL"},
    )

    def __init__(
        self,
        *args: Any,
        api_key: str | None = None,
        base_url: str | None = None,
        provider: str | None = None,
        reasoning_effort: str | None = None,
        max_steps: int | str | None = None,
        max_output_tokens: int | str | None = None,
        max_run_output_tokens: int | str | None = None,
        mem_limit: str | None = None,
        timeout: str | None = None,
        **kwargs: Any,
    ) -> None:
        self._api_key = (api_key or "").strip()
        self._base_url = (base_url or "").strip()
        self._provider = (provider or "").strip()
        self._reasoning_effort = (reasoning_effort or "").strip()
        self._max_steps = str(max_steps).strip() if max_steps is not None else ""
        self._max_output_tokens = (
            str(max_output_tokens).strip() if max_output_tokens is not None else ""
        )
        self._max_run_output_tokens = (
            str(max_run_output_tokens).strip()
            if max_run_output_tokens is not None
            else ""
        )
        self._mem_limit = (mem_limit or "").strip()
        self._timeout = (timeout or "").strip()

        if base_url is not None and _parent_accepts_kwarg("base_url"):
            kwargs["base_url"] = base_url
        if reasoning_effort is not None and _parent_accepts_kwarg("reasoning_effort"):
            kwargs["reasoning_effort"] = reasoning_effort

        super().__init__(*args, **kwargs)

    @staticmethod
    def name() -> str:
        return "mass-bench"

    def version(self) -> str:
        return "0.1.0"

    async def install(self, environment: BaseEnvironment) -> None:
        pass

    async def configure(self, environment: BaseEnvironment) -> None:
        arch_res = await environment.exec("uname -m")
        arch = (arch_res.stdout or "").strip()
        goarch = "arm64" if arch in ("aarch64", "arm64") else "amd64"
        local_bin = DIST_DIR / f"mass-bench-linux-{goarch}"
        if not local_bin.exists():
            raise FileNotFoundError(f"Missing binary: {local_bin}")

        await environment.upload_file(local_bin, "/usr/local/bin/mass-bench")
        await self.exec_as_root(environment, command="chmod +x /usr/local/bin/mass-bench")
        host_ca = Path("/etc/ssl/certs/ca-certificates.crt")
        if host_ca.exists():
            await self.exec_as_root(environment, command="mkdir -p /etc/ssl/certs")
            await environment.upload_file(host_ca, "/etc/ssl/certs/ca-certificates.crt")

    def _resolve_provider(self) -> str:
        if self._provider:
            return self._provider
        api_format = getattr(self.model_connection, "api_format", None)
        if _OPENAI_RESPONSES_FORMAT is not None and api_format == _OPENAI_RESPONSES_FORMAT:
            return "openai-responses"
        conn_provider = (getattr(self.model_connection, "provider", None) or "").strip()
        if conn_provider in ("openai", "openai-responses", "responses", "ark"):
            return conn_provider
        return os.environ.get("MASS_PROVIDER", "openai").strip() or "openai"

    @with_prompt_template
    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        provider = self._resolve_provider()
        max_steps = self._max_steps or os.environ.get("MASS_MAX_STEPS", "300")
        max_output_tokens = (
            self._max_output_tokens or os.environ.get("MASS_MAX_OUTPUT_TOKENS", "32000")
        )
        max_run_output_tokens = (
            self._max_run_output_tokens or os.environ.get("MASS_MAX_RUN_OUTPUT_TOKENS", "")
        )
        mem_limit = self._mem_limit or os.environ.get("MASS_MEM_LIMIT", "")
        timeout = self._timeout or os.environ.get("MASS_TIMEOUT", "8h")

        env = dict(self.model_connection.env)
        api_key = (
            self._api_key
            or env.pop("MASS_API_KEY", "").strip()
            or (getattr(self.model_connection, "api_key", None) or "").strip()
        )
        base_url = (
            self._base_url
            or env.pop("MASS_BASE_URL", "").strip()
            or (getattr(self.model_connection, "base_url", None) or "").strip()
        )
        for secret_key in ("MASS_API_KEY", "MASS_BASE_URL", "OPENAI_API_KEY", "ARK_API_KEY"):
            env.pop(secret_key, None)

        if not api_key:
            raise ValueError(
                "Missing API key for mass-bench: pass --ak api_key=... or configure MASS_API_KEY / OPENAI_API_KEY."
            )

        env["SSL_CERT_FILE"] = "/etc/ssl/certs/ca-certificates.crt"
        model_id = (
            (self.model_connection.model_id or "").strip()
            or (getattr(self, "model_name", None) or "").strip()
        )
        reasoning_effort = (
            self._reasoning_effort
            or (getattr(self, "reasoning_effort", None) or "").strip()
            or os.environ.get("MASS_REASONING_EFFORT", "").strip()
        )

        cmd_parts = [
            "/usr/local/bin/mass-bench",
            f"--provider {shlex.quote(provider)}",
            f"--model {shlex.quote(model_id)}",
            f"--api-key {shlex.quote(api_key)}",
            f"--max-steps {shlex.quote(max_steps)}",
            f"--max-output-tokens {shlex.quote(max_output_tokens)}",
            f"--timeout {shlex.quote(timeout)}",
            "--trajectory /logs/agent/trajectory.json",
        ]
        if base_url:
            cmd_parts.append(f"--base-url {shlex.quote(base_url)}")
        if reasoning_effort:
            cmd_parts.append(f"--reasoning-effort {shlex.quote(reasoning_effort)}")
        if max_run_output_tokens:
            cmd_parts.append(
                f"--max-run-output-tokens {shlex.quote(max_run_output_tokens)}"
            )
        if mem_limit:
            cmd_parts.append(f"--mem-limit {shlex.quote(mem_limit)}")
        cmd_parts.append(f"--instruction {shlex.quote(instruction)}")

        await self.exec_as_agent(environment, command=" ".join(cmd_parts), env=env)

    def populate_context_post_run(self, context: AgentContext) -> None:
        traj_path = self.logs_dir / "trajectory.json"
        if not traj_path.exists():
            return
        data = json.loads(traj_path.read_text(encoding="utf-8"))
        metrics = data.get("final_metrics") or {}
        context.n_input_tokens = metrics.get("total_prompt_tokens")
        context.n_output_tokens = metrics.get("total_completion_tokens")
        context.n_cache_tokens = metrics.get("total_cached_tokens")

