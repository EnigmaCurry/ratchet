import java.util.Properties

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

// ---------------------------------------------------------------------------
// Configuration resolution.
//
// Precedence (highest wins):
//   1. environment variables (RATCHET_HOST, RATCHET_APPLICATION_ID, ...)
//   2. android/local.properties (machine-specific)
//   3. Gradle properties (android/gradle.properties)
// ---------------------------------------------------------------------------

val localProperties = Properties().apply {
    val file = rootProject.file("local.properties")
    if (file.exists()) {
        file.inputStream().use { load(it) }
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
    return default
}

val ratchetHost = resolve("RATCHET_HOST", "ratchet.d.rymcg.tech")
val ratchetApplicationId = resolve("RATCHET_APPLICATION_ID", "tech.rymcg.ratchet")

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

        // Used by AndroidManifest.xml for the TWA DEFAULT_URL and App Links host.
        manifestPlaceholders["ratchetHost"] = ratchetHost

        // Used by RatchetConfig.kt to build the default origin.
        buildConfigField("String", "RATCHET_HOST", "\"$ratchetHost\"")

        // Digital Asset Links statement for Chrome's TWA verification. Kept in
        // lock-step with the configured host so App Links / TWA validation works
        // for any RATCHET_HOST (matches the server-side RATCHET_ANDROID_PACKAGE).
        resValue(
            "string",
            "asset_statements",
            "[{\"relation\":[\"delegate_permission/common.handle_all_urls\"]," +
                "\"target\":{\"namespace\":\"web\",\"site\":\"https://$ratchetHost\"}}]",
        )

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
    // Trusted Web Activity shell (LauncherActivity).
    implementation("com.google.androidbrowserhelper:androidbrowserhelper:2.5.0")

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
