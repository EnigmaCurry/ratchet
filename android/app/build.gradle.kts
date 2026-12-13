import java.util.Properties

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

// ---------------------------------------------------------------------------
// Configuration resolution.
//
// Precedence (highest wins):
//   1. environment variables (RATCHET_HOSTS, RATCHET_HOST, RATCHET_APPLICATION_ID, ...)
//      (setting RATCHET_HOSTS="" explicitly forces a universal APK even if ../.env sets a host)
//   2. android/local.properties (machine-specific)
//   3. Gradle properties (android/gradle.properties)
//   4. repo root ../.env (RATCHET_TRAEFIK_HOST, RATCHET_ANDROID_PACKAGE, ...)
// ---------------------------------------------------------------------------

val localProperties = Properties().apply {
    val file = rootProject.file("local.properties")
    if (file.exists()) {
        file.inputStream().use { load(it) }
    }
}

val rootDotEnv: Map<String, String> = buildMap {
    val file = rootProject.file("../.env")
    if (file.exists()) {
        file.forEachLine { rawLine ->
            val line = rawLine.trim()
            if (line.isEmpty() || line.startsWith("#")) return@forEachLine
            val stripped = line.removePrefix("export ").trim()
            val eq = stripped.indexOf('=')
            if (eq <= 0) return@forEachLine
            val k = stripped.substring(0, eq).trim()
            var v = stripped.substring(eq + 1).trim()
            if (v.length >= 2 && (
                    (v.startsWith("\"") && v.endsWith("\"")) ||
                        (v.startsWith("'") && v.endsWith("'"))
                    )
            ) {
                v = v.substring(1, v.length - 1)
            }
            if (k.isNotEmpty()) put(k, v)
        }
    }
}

fun envOrBlank(name: String): String = System.getenv(name).orEmpty()

fun resolve(name: String, default: String): String {
    val env = envOrBlank(name)
    if (env.isNotBlank()) return env
    val local = (localProperties.getProperty(name) ?: "").trim()
    if (local.isNotBlank()) return local
    val gradle = (findProperty(name) as? String)?.trim().orEmpty()
    if (gradle.isNotBlank()) return gradle
    val dotEnv = rootDotEnv[name]?.trim().orEmpty()
    if (dotEnv.isNotBlank()) return dotEnv
    return default
}

// Comma-separated list of trusted hosts for build-time Digital Asset Links
// (fullscreen TWA without URL bar). Automatically falls back to
// RATCHET_TRAEFIK_HOST in repo root ../.env when present. Pass RATCHET_HOSTS=""
// explicitly to build a universal shareable APK with no pre-verified host.
val rawHosts = if (System.getenv().containsKey("RATCHET_HOSTS")) {
    envOrBlank("RATCHET_HOSTS")
} else {
    resolve(
        "RATCHET_HOSTS",
        resolve(
            "RATCHET_HOST",
            resolve("RATCHET_TRAEFIK_HOST", ""),
        ),
    )
}
val trustedHosts = rawHosts
    .split(",")
    .map {
        it.trim()
            .removePrefix("https://")
            .removePrefix("http://")
            .trimEnd('/')
    }
    .filter { it.isNotBlank() }
    .distinct()

logger.lifecycle(
    "Ratchet TWA hosts: ${
        if (trustedHosts.isEmpty()) "(universal — runtime server setup)" else trustedHosts.joinToString(", ")
    }",
)

val defaultOrigin = trustedHosts.firstOrNull()?.let { "https://$it" } ?: ""
val ratchetApplicationId = resolve(
    "RATCHET_APPLICATION_ID",
    resolve("RATCHET_ANDROID_PACKAGE", "tech.rymcg.ratchet"),
)

// Release signing (all four values must be present to enable release signing).
val keystorePath = resolve("RATCHET_KEYSTORE_PATH", "")
val keystorePassword = resolve("RATCHET_KEYSTORE_PASSWORD", "")
val keyAlias = resolve("RATCHET_KEY_ALIAS", "")
val keyPassword = resolve("RATCHET_KEY_PASSWORD", "")

android {
    namespace = "tech.rymcg.ratchet"
    compileSdk = 35

    defaultConfig {
        applicationId = ratchetApplicationId
        minSdk = 26
        targetSdk = 35
        versionCode = 1
        versionName = "1.0.0"

        // Optional initial origin when RATCHET_HOSTS / RATCHET_HOST is provided
        // at build time; empty for universal shareable APKs.
        buildConfigField("String", "DEFAULT_ORIGIN", "\"$defaultOrigin\"")

        // Digital Asset Links statements consumed by Chrome for fullscreen TWA
        // verification on any build-time-declared hosts (empty JSON array for
        // universal APKs, which still work in Chrome Custom Tabs for any host).
        // NOTE: Android's aapt2 strips unescaped double quotes inside XML
        // <string> resources, so every JSON quote MUST be backslash-escaped
        // (`\"`) in gradleResValues.xml to produce valid JSON at runtime.
        val statementsJson = trustedHosts.joinToString(
            prefix = "[",
            postfix = "]",
            separator = ",",
        ) { host ->
            """{\"relation\":[\"delegate_permission/common.handle_all_urls\",\"delegate_permission/common.use_as_origin\"],\"target\":{\"namespace\":\"web\",\"site\":\"https://$host\"}}"""
        }
        resValue("string", "asset_statements", statementsJson)

        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
    }

    buildFeatures {
        buildConfig = true
    }

    signingConfigs {
        if (keystorePath.isNotBlank() && keystorePassword.isNotBlank() &&
            keyAlias.isNotBlank() && keyPassword.isNotBlank()
        ) {
            create("release") {
                storeFile = rootProject.file(keystorePath)
                storePassword = keystorePassword
                keyAlias = keyAlias
                keyPassword = keyPassword
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro",
            )
            // Signs only when the release signing config resolved above.
            signingConfig = signingConfigs.findByName("release")
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_1_8
        targetCompatibility = JavaVersion.VERSION_1_8
    }

    kotlinOptions {
        jvmTarget = "1.8"
    }
}

dependencies {
    // Trusted Web Activity shell + Custom Tabs postMessage bridge.
    implementation("com.google.androidbrowserhelper:androidbrowserhelper:2.5.0")
    implementation("androidx.browser:browser:1.8.0")

    // UnifiedPush connector (2.x: onNewEndpoint(endpoint: String), onMessage(message: ByteArray)).
    implementation("org.unifiedpush.android:connector:2.5.0")

    // HTTPS client for /api/push/device/*.
    implementation("com.squareup.okhttp3:okhttp:4.12.0")

    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("com.google.android.material:material:1.12.0")

    // Hourly push backstop check (missed-message safety net).
    implementation("androidx.work:work-runtime-ktx:2.10.0")

    // JVM unit tests (PushCryptoTest): JUnit 4 + a real org.json for JSON parsing.
    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303")
}
