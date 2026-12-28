import java.net.URI
import java.net.URISyntaxException
import java.util.Locale
import java.util.Properties

plugins {
    id("com.android.application")
}

// The native WebView shell loads exactly one HTTPS origin. The origin is baked
// into the manifest by scripts/build-android-native.sh (which derives it from
// `tailscale status`, --start-url or PLATFORM_TWA_START_URL). Direct Gradle
// users must pass -PnativeStartUrl=https://<node>.<tailnet>.ts.net/.
//
// Keep this validation in sync with OriginPolicy.canonicalizeStartUrl() in the
// app: the runtime re-checks the value read from the manifest.
fun canonicalHttpsOrigin(raw: String): String {
    val value = raw.trim()
    if (value.isEmpty()) {
        throw GradleException("nativeStartUrl must not be empty")
    }
    val uri: URI = try {
        URI(value)
    } catch (e: URISyntaxException) {
        throw GradleException("nativeStartUrl is not a valid URL: $raw")
    }
    if (!"https".equals(uri.scheme, ignoreCase = true)) {
        throw GradleException("nativeStartUrl must use https://, got: $raw")
    }
    if (uri.rawUserInfo != null) {
        throw GradleException("nativeStartUrl must not contain userinfo: $raw")
    }
    if (uri.rawQuery != null || uri.rawFragment != null) {
        throw GradleException("nativeStartUrl must not contain a query or fragment: $raw")
    }
    val path = uri.rawPath ?: ""
    if (path.isNotEmpty() && path != "/") {
        throw GradleException("nativeStartUrl must point at the origin root (no path other than /): $raw")
    }
    if (uri.port != -1 && uri.port != 443) {
        throw GradleException("nativeStartUrl must use the default HTTPS port: $raw")
    }
    var host = (uri.host ?: throw GradleException("nativeStartUrl has no hostname: $raw"))
        .lowercase(Locale.ROOT)
    if (host.endsWith(".")) {
        host = host.dropLast(1)
    }
    val dnsName = Regex(
        "^(?=.{1,253}$)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\\.)+" +
            "[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$"
    )
    if (!dnsName.matches(host)) {
        throw GradleException("nativeStartUrl hostname is not a valid fully-qualified DNS name: $raw")
    }
    if (Regex("^[0-9.]+$").matches(host)) {
        throw GradleException("nativeStartUrl must use a DNS name, not an IP address: $raw")
    }
    if (host == "localhost" || host.endsWith(".local") || host.endsWith(".localhost")) {
        throw GradleException("nativeStartUrl must be the public HTTPS entry, not localhost/.local: $raw")
    }
    return "https://$host/"
}

val rawNativeStartUrl: String = (findProperty("nativeStartUrl") as String?)
    ?: throw GradleException(
        "nativeStartUrl is required: pass -PnativeStartUrl=https://<node>.<tailnet>.ts.net/ " +
            "(scripts/build-android-native.sh does this from tailscale status)."
    )
val nativeStartUrl: String = canonicalHttpsOrigin(rawNativeStartUrl)

// Version: explicit Gradle properties win (the build script passes the client
// version); otherwise read client/package.json and derive versionCode with the
// same x.y.z -> major*10000 + minor*100 + patch rule as the TWA module.
fun readClientVersion(): String {
    val file = rootProject.file("../client/package.json")
    if (!file.isFile) {
        throw GradleException("Cannot read $file; pass -PappVersionName and -PappVersionCode")
    }
    val match = Regex("\"version\"\\s*:\\s*\"([^\"]+)\"").find(file.readText())
        ?: throw GradleException("No version field in $file; pass -PappVersionName and -PappVersionCode")
    return match.groupValues[1]
}

val nativeVersionName: String =
    ((findProperty("appVersionName") as String?) ?: readClientVersion()).trim()
if (!Regex("^[0-9]+\\.[0-9]+\\.[0-9]+$").matches(nativeVersionName)) {
    throw GradleException("appVersionName must be x.y.z, got: $nativeVersionName")
}
val versionCodeProperty = findProperty("appVersionCode") as String?
val nativeVersionCode: Int = if (versionCodeProperty != null) {
    versionCodeProperty.trim().toIntOrNull()
        ?: throw GradleException("appVersionCode must be an integer, got: $versionCodeProperty")
} else {
    val parts = nativeVersionName.split(".")
    parts[0].toInt() * 10000 + parts[1].toInt() * 100 + parts[2].toInt()
}
if (nativeVersionCode <= 0) {
    throw GradleException("appVersionCode must be positive, got: $nativeVersionCode")
}

// Share the TWA release signing material if it is present; otherwise the
// release build type falls back to the Android debug key. The distribution
// script still refuses to build a release without the release keystore.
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
    namespace = "com.platform.pwa.shell"
    compileSdk = 36
    // Pin the installed SDK build-tools so AGP never tries to auto-download a
    // different default version during the build.
    buildToolsVersion = "36.0.0"

    defaultConfig {
        applicationId = "com.platform.pwa.shell"
        minSdk = 26
        targetSdk = 36
        versionCode = nativeVersionCode
        versionName = nativeVersionName
        // Expanded by the manifest into MainActivity's START_URL meta-data.
        manifestPlaceholders["nativeStartUrl"] = nativeStartUrl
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
            // Prefer the shared release key; fall back to the debug key only
            // when no release material is configured (the build script
            // rejects that case for distribution builds).
            signingConfig = signingConfigs.findByName("release") ?: signingConfigs.getByName("debug")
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

    testOptions {
        unitTests.isIncludeAndroidResources = false
    }
}

dependencies {
    // Only dependency: JUnit for the pure-Java policy tests. The app itself
    // uses only the Android framework (android.app.Activity + android.webkit).
    testImplementation("junit:junit:4.13.2")
}
