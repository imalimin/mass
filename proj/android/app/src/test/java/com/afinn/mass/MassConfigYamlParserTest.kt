package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class MassConfigYamlParserTest {
    @Test
    fun parsesAndroidAndBackendSectionsWithoutCrossSectionCollision() {
        val yaml = """
            # Root comment
            http:
              listen: "127.0.0.1:8080"
            database:
              dsn: "user:pass#1@tcp(8.134.140.85:3306)/mass?charset=utf8mb4" # inline comment
            tos:
              endpoint: "https://tos-cn-guangzhou.volces.com"
              region: "cn-guangzhou"
              bucket: "afinn"
              prefix: "mass/"
              access_key: "ak-test"
              secret_key: "sk-test=="
            secrets:
              master_key: "h+m+KrsMdvZVXvqBLcnXfMh7+c9WtU29ixahequjJ/o=" # base64 key
            creativity:
              agent_id: "creativity-agent-id"
              agent_workspace_id: "creativity-space-id"
            android:
              openapi_token: "tok_abc_123"
              space_id: "4lca4gankkuxip2p"
              agent_id: "szqcoir3iaxi6ay4"
              port: 15400
        """.trimIndent()

        val cfg = MassConfig.parseYaml(yaml)
        assertEquals("", cfg.configError)
        assertEquals("tok_abc_123", cfg.openapiToken)
        assertEquals("4lca4gankkuxip2p", cfg.spaceId)
        assertEquals("szqcoir3iaxi6ay4", cfg.agentId)
        assertEquals(15400, cfg.port)
        assertEquals("user:pass#1@tcp(8.134.140.85:3306)/mass?charset=utf8mb4", cfg.mariadbDsn)
        assertEquals("https://tos-cn-guangzhou.volces.com", cfg.tosEndpoint)
        assertEquals("cn-guangzhou", cfg.tosRegion)
        assertEquals("afinn", cfg.tosBucket)
        assertEquals("mass/", cfg.tosPrefix)
        assertEquals("ak-test", cfg.tosAccessKey)
        assertEquals("sk-test==", cfg.tosSecretKey)
        assertEquals("h+m+KrsMdvZVXvqBLcnXfMh7+c9WtU29ixahequjJ/o=", cfg.masterKey)
        assertTrue(cfg.hasAndroidClientConfig())
        assertTrue(cfg.hasFullBackendCredentials())
        assertTrue(cfg.canStartLocalServer())
    }

    @Test
    fun reportsMissingRequiredAndroidFields() {
        val yaml = """
            database:
              dsn: "user:pass@tcp(127.0.0.1:3306)/mass"
            tos:
              endpoint: "https://tos.example.com"
              region: "cn-guangzhou"
              bucket: "b"
              access_key: "ak"
              secret_key: "sk"
            secrets:
              master_key: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
            android:
              space_id: "4lca4gankkuxip2p"
        """.trimIndent()

        val cfg = MassConfig.parseYaml(yaml)
        assertFalse(cfg.hasAndroidClientConfig())
        assertTrue(cfg.configError.contains("android.openapi_token"))
        assertTrue(cfg.configError.contains("android.agent_id"))
        assertFalse(cfg.canStartLocalServer())
    }
}
