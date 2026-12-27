import org.gradle.api.GradleException

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.jetbrains.kotlin.android)
}

val repoRootMassYaml = rootProject.projectDir.resolve("../../mass.yaml").canonicalFile
val repoRootBuiltinSkillsJson = rootProject.projectDir.resolve("../../builtin-skills.json").canonicalFile
val generatedMassAssetsDir = layout.buildDirectory.dir("generated/massAssets")

val bundleMassYaml = tasks.register("bundleMassYaml") {
    inputs.file(repoRootMassYaml).optional()
    inputs.file(repoRootBuiltinSkillsJson).optional()
    outputs.dir(generatedMassAssetsDir)
    outputs.upToDateWhen {
        val outDir = generatedMassAssetsDir.get().asFile
        val yamlOk = repoRootMassYaml.isFile && outDir.resolve("mass.yaml").isFile
        val builtinOk = if (repoRootBuiltinSkillsJson.isFile) {
            outDir.resolve("builtin-skills.json").isFile
        } else {
            !outDir.resolve("builtin-skills.json").exists()
        }
        yamlOk && builtinOk
    }
    doLast {
        if (!repoRootMassYaml.isFile || !repoRootMassYaml.canRead()) {
            throw GradleException(
                "Required mass.yaml not found at ${repoRootMassYaml.absolutePath}. " +
                    "Please place mass.yaml in the repository root before building the APK."
            )
        }
        val outDir = generatedMassAssetsDir.get().asFile
        outDir.mkdirs()
        repoRootMassYaml.copyTo(outDir.resolve("mass.yaml"), overwrite = true)
        val bundledBuiltin = outDir.resolve("builtin-skills.json")
        if (repoRootBuiltinSkillsJson.isFile && repoRootBuiltinSkillsJson.canRead()) {
            repoRootBuiltinSkillsJson.copyTo(bundledBuiltin, overwrite = true)
        } else if (bundledBuiltin.exists()) {
            bundledBuiltin.delete()
        }
    }
}

android {
    namespace = "com.afinn.mass"
    compileSdk = 34

    sourceSets {
        getByName("main") {
            assets.srcDir(generatedMassAssetsDir)
        }
    }

    defaultConfig {
        applicationId = "com.afinn.mass"
        minSdk = 24
        targetSdk = 34
        versionCode = 1
        versionName = "1.0"

        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
        vectorDrawables {
            useSupportLibrary = true
        }
        ndk {
            abiFilters += "arm64-v8a"
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro"
            )
        }
    }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_1_8
        targetCompatibility = JavaVersion.VERSION_1_8
    }
    kotlinOptions {
        jvmTarget = "1.8"
    }
    buildFeatures {
        compose = true
    }
    composeOptions {
        kotlinCompilerExtensionVersion = "1.5.1"
    }
    packaging {
        jniLibs {
            useLegacyPackaging = true
        }
        resources {
            excludes += "/META-INF/{AL2.0,LGPL2.1}"
        }
    }
}

dependencies {

    implementation(libs.androidx.core.ktx)
    implementation(libs.androidx.lifecycle.runtime.ktx)
    implementation(libs.androidx.activity.compose)
    implementation(platform(libs.androidx.compose.bom))
    implementation(libs.androidx.ui)
    implementation(libs.androidx.ui.graphics)
    implementation(libs.androidx.ui.tooling.preview)
    implementation(libs.androidx.material3)
    testImplementation(libs.junit)
    androidTestImplementation(libs.androidx.junit)
    androidTestImplementation(libs.androidx.espresso.core)
    androidTestImplementation(platform(libs.androidx.compose.bom))
    androidTestImplementation(libs.androidx.ui.test.junit4)
    debugImplementation(libs.androidx.ui.tooling)
    debugImplementation(libs.androidx.ui.test.manifest)
}

tasks.matching {
    it.name == "preBuild" ||
        (it.name.startsWith("merge") && it.name.endsWith("Assets")) ||
        (it.name.startsWith("generate") && it.name.endsWith("Assets"))
}.configureEach {
    dependsOn(bundleMassYaml)
}