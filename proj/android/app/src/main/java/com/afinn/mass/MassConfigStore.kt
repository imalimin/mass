package com.afinn.mass

import android.content.Context
import android.net.ConnectivityManager
import org.json.JSONObject
import java.io.File
import java.net.Inet4Address

data class MassConfig(
    val mode: String = MassStatus.MODE_FULL,
    val port: Int = DEFAULT_PORT,
    val openapiToken: String = "",
    val spaceId: String = "",
    val agentId: String = "",
    val remoteBaseUrl: String = "",
    val mariadbDsn: String = "",
    val tosEndpoint: String = "",
    val tosRegion: String = "",
    val tosBucket: String = "",
    val tosPrefix: String = "mass/",
    val tosAccessKey: String = "",
    val tosSecretKey: String = "",
    val masterKey: String = "",
    val rawYaml: String = "",
    val configError: String = ""
) {
    val listenAddress: String get() = "127.0.0.1:$port"
    val publicUrl: String get() = "http://127.0.0.1:$port"
    val useRemoteServer: Boolean get() = remoteBaseUrl.isNotBlank()

    fun effectiveApiBaseUrl(status: MassStatus): String {
        if (remoteBaseUrl.isNotBlank()) {
            return remoteBaseUrl.trim().trimEnd('/')
        }
        if (status.url.isNotBlank()) {
            return status.url.trim().trimEnd('/')
        }
        return publicUrl
    }

    fun hasTosCredentials(): Boolean {
        return tosEndpoint.isNotBlank() &&
            tosRegion.isNotBlank() &&
            tosBucket.isNotBlank() &&
            tosAccessKey.isNotBlank() &&
            tosSecretKey.isNotBlank()
    }

    fun hasFullBackendCredentials(): Boolean {
        return mariadbDsn.isNotBlank() &&
            hasTosCredentials() &&
            masterKey.isNotBlank()
    }

    fun hasAndroidClientConfig(): Boolean {
        return openapiToken.isNotBlank() &&
            spaceId.isNotBlank() &&
            agentId.isNotBlank()
    }

    fun canStartLocalServer(): Boolean {
        return !useRemoteServer && configError.isBlank() && hasFullBackendCredentials()
    }

    fun vmDir(context: Context): File = File(context.filesDir, "mass-vm")

    fun toVmImageDownloadRequestJson(context: Context): String {
        return JSONObject().apply {
            put("vm_dir", vmDir(context).absolutePath)
            put("tos_prefix", tosPrefix.trim().ifEmpty { "mass/" })
            put("config_yaml", rawYaml)
        }.toString()
    }

    fun toStartRequestJson(context: Context): String {
        val workspaceDir = File(context.filesDir, "mass-workspaces")
        val tmpDir = File(context.cacheDir, "mass-tmp")
        val builtinManifestFile = syncBundledBuiltinManifest(context)
        val env = JSONObject().apply {
            val hostDns = detectHostIpv4DnsServers(context)
            if (hostDns.isNotEmpty()) {
                put("MASS_ANDROID_VM_DNS", hostDns)
            }
        }
        return JSONObject().apply {
            put("mode", mode)
            put("listen", listenAddress)
            put("public_url", publicUrl)
            put("workspace_temp_root", workspaceDir.absolutePath)
            put("tmp_dir", tmpDir.absolutePath)
            put("native_lib_dir", context.applicationInfo.nativeLibraryDir.orEmpty())
            put("vm_dir", vmDir(context).absolutePath)
            put("vm_memory_mb", 512)
            put("vm_idle_timeout_sec", 600)
            put("tos_prefix", tosPrefix.trim().ifEmpty { "mass/" })
            if (builtinManifestFile != null) {
                put("builtin_manifest_path", builtinManifestFile.absolutePath)
            }
            put("config_yaml", rawYaml)
            put("env", env)
        }.toString()
    }

    companion object {
        const val DEFAULT_PORT = 15336
        const val ASSET_MASS_YAML = "mass.yaml"
        const val ASSET_BUILTIN_SKILLS_JSON = "builtin-skills.json"

        fun syncBundledBuiltinManifest(context: Context): File? {
            return runCatching {
                val target = File(context.filesDir, ASSET_BUILTIN_SKILLS_JSON)
                context.assets.open(ASSET_BUILTIN_SKILLS_JSON).use { input ->
                    target.outputStream().use { output ->
                        input.copyTo(output)
                    }
                }
                target
            }.getOrNull()
        }

        fun detectHostIpv4DnsServers(context: Context): String {
            return runCatching {
                val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
                    ?: return@runCatching ""
                val active = cm.activeNetwork ?: return@runCatching ""
                val props = cm.getLinkProperties(active) ?: return@runCatching ""
                props.dnsServers
                    .filterIsInstance<Inet4Address>()
                    .filter { !it.isLoopbackAddress && !it.isAnyLocalAddress && !it.isLinkLocalAddress }
                    .mapNotNull { it.hostAddress }
                    .filterNot { it.startsWith("10.0.2.") }
                    .distinct()
                    .joinToString(",")
            }.getOrDefault("")
        }

        fun parseYaml(yamlText: String): MassConfig {
            val values = parseFlatYamlMappings(yamlText)
            val port = values["android.port"]?.toIntOrNull()?.takeIf { it in 1024..65535 } ?: DEFAULT_PORT
            val remoteBaseUrl = values["android.remote_base_url"].orEmpty().trim()
            val config = MassConfig(
                mode = MassStatus.MODE_FULL,
                port = port,
                openapiToken = values["android.openapi_token"].orEmpty().trim(),
                spaceId = values["android.space_id"].orEmpty().trim(),
                agentId = values["android.agent_id"].orEmpty().trim(),
                remoteBaseUrl = remoteBaseUrl,
                mariadbDsn = values["database.dsn"].orEmpty().trim(),
                tosEndpoint = values["tos.endpoint"].orEmpty().trim(),
                tosRegion = values["tos.region"].orEmpty().trim(),
                tosBucket = values["tos.bucket"].orEmpty().trim(),
                tosPrefix = values["tos.prefix"].orEmpty().trim().ifEmpty { "mass/" },
                tosAccessKey = values["tos.access_key"].orEmpty().trim(),
                tosSecretKey = values["tos.secret_key"].orEmpty().trim(),
                masterKey = values["secrets.master_key"].orEmpty().trim(),
                rawYaml = yamlText
            )
            val missing = buildList {
                if (config.openapiToken.isBlank()) add("android.openapi_token")
                if (config.spaceId.isBlank()) add("android.space_id")
                if (config.agentId.isBlank()) add("android.agent_id")
                if (!config.useRemoteServer) {
                    if (config.mariadbDsn.isBlank()) add("database.dsn")
                    if (config.tosEndpoint.isBlank()) add("tos.endpoint")
                    if (config.tosRegion.isBlank()) add("tos.region")
                    if (config.tosBucket.isBlank()) add("tos.bucket")
                    if (config.tosAccessKey.isBlank()) add("tos.access_key")
                    if (config.tosSecretKey.isBlank()) add("tos.secret_key")
                    if (config.masterKey.isBlank()) add("secrets.master_key")
                }
            }
            val err = if (missing.isNotEmpty()) {
                "mass.yaml 缺少必要配置项：${missing.joinToString(", ")}"
            } else {
                ""
            }
            return config.copy(configError = err)
        }

        internal fun parseFlatYamlMappings(yamlText: String): Map<String, String> {
            val result = mutableMapOf<String, String>()
            val stack = mutableListOf<Pair<Int, String>>()
            yamlText.lineSequence().forEach { rawLine ->
                val withoutBom = rawLine.removePrefix("\uFEFF")
                val stripped = stripYamlComment(withoutBom)
                if (stripped.isBlank()) return@forEach
                val trimmedStart = stripped.trimStart(' ')
                if (trimmedStart.startsWith("-")) return@forEach
                val indent = stripped.length - trimmedStart.length
                val colonIdx = findMappingColon(trimmedStart)
                if (colonIdx <= 0) return@forEach
                val key = trimmedStart.substring(0, colonIdx).trim().trim('"', '\'')
                if (key.isEmpty()) return@forEach
                val rawValue = trimmedStart.substring(colonIdx + 1).trim()
                while (stack.isNotEmpty() && stack.last().first >= indent) {
                    stack.removeAt(stack.lastIndex)
                }
                if (rawValue.isEmpty()) {
                    stack.add(indent to key)
                } else {
                    val fullKey = if (stack.isEmpty()) {
                        key
                    } else {
                        stack.joinToString(".") { it.second } + "." + key
                    }
                    result[fullKey] = unquoteYamlScalar(rawValue)
                }
            }
            return result
        }

        private fun stripYamlComment(line: String): String {
            var inSingle = false
            var inDouble = false
            var escaped = false
            for (i in line.indices) {
                val ch = line[i]
                if (inDouble) {
                    if (escaped) {
                        escaped = false
                    } else if (ch == '\\') {
                        escaped = true
                    } else if (ch == '"') {
                        inDouble = false
                    }
                    continue
                }
                if (inSingle) {
                    if (ch == '\'') {
                        if (i + 1 < line.length && line[i + 1] == '\'') {
                            continue
                        }
                        inSingle = false
                    }
                    continue
                }
                when (ch) {
                    '"' -> inDouble = true
                    '\'' -> inSingle = true
                    '#' -> {
                        if (i == 0 || line[i - 1].isWhitespace()) {
                            return line.substring(0, i).trimEnd()
                        }
                    }
                }
            }
            return line.trimEnd()
        }

        private fun findMappingColon(s: String): Int {
            var inSingle = false
            var inDouble = false
            var escaped = false
            for (i in s.indices) {
                val ch = s[i]
                if (inDouble) {
                    if (escaped) {
                        escaped = false
                    } else if (ch == '\\') {
                        escaped = true
                    } else if (ch == '"') {
                        inDouble = false
                    }
                    continue
                }
                if (inSingle) {
                    if (ch == '\'') inSingle = false
                    continue
                }
                when (ch) {
                    '"' -> inDouble = true
                    '\'' -> inSingle = true
                    ':' -> {
                        if (i + 1 == s.length || s[i + 1].isWhitespace()) {
                            return i
                        }
                    }
                }
            }
            return -1
        }

        private fun unquoteYamlScalar(raw: String): String {
            if (raw.length >= 2 && raw.startsWith("\"") && raw.endsWith("\"")) {
                val inner = raw.substring(1, raw.length - 1)
                val sb = StringBuilder(inner.length)
                var i = 0
                while (i < inner.length) {
                    val ch = inner[i]
                    if (ch == '\\' && i + 1 < inner.length) {
                        when (val next = inner[i + 1]) {
                            '\\' -> sb.append('\\')
                            '"' -> sb.append('"')
                            'n' -> sb.append('\n')
                            'r' -> sb.append('\r')
                            't' -> sb.append('\t')
                            else -> sb.append(next)
                        }
                        i += 2
                    } else {
                        sb.append(ch)
                        i++
                    }
                }
                return sb.toString()
            }
            if (raw.length >= 2 && raw.startsWith("'") && raw.endsWith("'")) {
                return raw.substring(1, raw.length - 1).replace("''", "'")
            }
            return raw
        }
    }
}

object MassConfigStore {
    @Volatile
    private var cached: MassConfig? = null

    fun load(context: Context): MassConfig {
        cached?.let { return it }
        synchronized(this) {
            cached?.let { return it }
            val loaded = runCatching {
                val yamlText = context.assets.open(MassConfig.ASSET_MASS_YAML)
                    .bufferedReader(Charsets.UTF_8)
                    .use { it.readText() }
                MassConfig.parseYaml(yamlText)
            }.getOrElse { err ->
                MassConfig(configError = "无法读取内置 mass.yaml：${err.message ?: err.javaClass.simpleName}")
            }
            cached = loaded
            return loaded
        }
    }
}
