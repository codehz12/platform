import java.util.Properties

plugins {
    id("com.android.application")
}

// The TWA's start URL and the assetlinks.json origin must be the same HTTPS
// origin. scripts/build-android.sh derives it from `tailscale status` (or
// --start-url) and passes it on the Gradle command line; direct Gradle users
// must pass -PtwaStartUrl=https://<node>.<tailnet>.ts.net/ as well.
val twaStartUrl: String = (findProperty("twaStartUrl") as String?)
    ?: System.getenv("PLATFORM_TWA_START_URL")
    ?: throw GradleException(
        "twaStartUrl is required: pass -PtwaStartUrl=https://<node>.<tailnet>.ts.net/ " +
            "(scripts/build-android.sh does this from tailscale status)."
    )
if (!Regex("^https://[A-Za-z0-9.-]+/$").matches(twaStartUrl)) {
    throw GradleException(
        "twaStartUrl must be an HTTPS origin with a root path and no query/fragment, got: $twaStartUrl"
    )
}

val appVersionName: String = (findProperty("appVersionName") as String?) ?: "0.1.0"
val appVersionCode: Int = ((findProperty("appVersionCode") as String?) ?: "100").toInt()

// Release signing is read from android/keystore/keystore.properties (created by
// scripts/android-init-signing.sh, mode 0600, git-ignored) or environment
// variables. Passwords are never hard-coded in this file or printed by the
// build script.
val keystorePropertiesFile = rootProject.file("keystore/keystore.properties")
val keystoreProperties = Properties().apply {
    if (keystorePropertiesFile.isFile) {
        keystorePropertiesFile.inputStream().use { load(it) }
    }
}
val releaseStorePath: String? =
    System.getenv("PLATFORM_ANDROID_KEYSTORE")?.takeIf { it.isNotBlank() }
        ?: keystoreProperties.getProperty("storeFile")
val releaseStorePassword: String? =
    System.getenv("PLATFORM_ANDROID_KEYSTORE_PASSWORD")?.takeIf { it.isNotEmpty() }
        ?: keystoreProperties.getProperty("storePassword")
val releaseKeyAlias: String? =
    System.getenv("PLATFORM_ANDROID_KEY_ALIAS")?.takeIf { it.isNotEmpty() }
        ?: keystoreProperties.getProperty("keyAlias")
val releaseKeyPassword: String? =
    System.getenv("PLATFORM_ANDROID_KEY_PASSWORD")?.takeIf { it.isNotEmpty() }
        ?: keystoreProperties.getProperty("keyPassword")
val releaseStoreFile: File? = releaseStorePath?.let { rootProject.file(it) }
val hasReleaseSigning =
    releaseStoreFile != null && releaseStoreFile.isFile &&
        !releaseStorePassword.isNullOrEmpty() &&
        !releaseKeyAlias.isNullOrEmpty() &&
        !releaseKeyPassword.isNullOrEmpty()

android {
    namespace = "com.platform.pwa"
    compileSdk = 36
    // Pin the installed SDK build-tools so AGP never tries to auto-download a
    // different default version during the build.
    buildToolsVersion = "36.0.0"

    defaultConfig {
        applicationId = "com.platform.pwa"
        // androidx.browser / androidbrowserhelper 2.8.0 require minSdk 24.
        minSdk = 24
        targetSdk = 36
        versionCode = appVersionCode
        versionName = appVersionName
        // Expanded by the manifest into the TWA activity's DEFAULT_URL.
        manifestPlaceholders["twaStartUrl"] = twaStartUrl
    }

    signingConfigs {
        if (hasReleaseSigning) {
            create("release") {
                storeFile = releaseStoreFile!!
                storePassword = releaseStorePassword
                keyAlias = releaseKeyAlias
                keyPassword = releaseKeyPassword
                enableV1Signing = true
                enableV2Signing = true
                enableV3Signing = true
                enableV4Signing = false
            }
        }
    }

    buildTypes {
        getByName("release") {
            isMinifyEnabled = false
            isShrinkResources = false
            signingConfig = signingConfigs.findByName("release")
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro",
            )
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    buildFeatures {
        buildConfig = false
    }
}

val buildingRelease = gradle.startParameter.taskNames.any {
    it.contains("Release", ignoreCase = true)
}
if (buildingRelease && !hasReleaseSigning) {
    throw GradleException(
        "Release signing is not configured: expected $keystorePropertiesFile " +
            "(or PLATFORM_ANDROID_KEYSTORE* environment variables). " +
            "Run scripts/android-init-signing.sh, then scripts/build-android.sh."
    )
}

dependencies {
    implementation("com.google.androidbrowserhelper:androidbrowserhelper:2.8.0")
}
