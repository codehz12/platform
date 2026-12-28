pluginManagement {
    repositories {
        // Optional fast mirrors (e.g. in mainland China). Official repositories
        // remain configured as fallbacks. scripts/build-android.sh passes
        // PLATFORM_MAVEN_MIRROR=aliyun only when the caller asks for it.
        if (System.getenv("PLATFORM_MAVEN_MIRROR") == "aliyun") {
            maven { url = uri("https://maven.aliyun.com/repository/google") }
            maven { url = uri("https://maven.aliyun.com/repository/central") }
            maven { url = uri("https://maven.aliyun.com/repository/gradle-plugin") }
        }
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        if (System.getenv("PLATFORM_MAVEN_MIRROR") == "aliyun") {
            maven { url = uri("https://maven.aliyun.com/repository/google") }
            maven { url = uri("https://maven.aliyun.com/repository/central") }
        }
        google()
        mavenCentral()
    }
}

rootProject.name = "PlatformTWA"
include(":app")
// Wave 10 P2-1: native WebView hybrid shell (com.platform.pwa.shell), coexists
// with the TWA module. Build it only when its nativeStartUrl is supplied so the
// existing TWA build script/IDE tasks do not require or configure this module.
if (gradle.startParameter.projectProperties.containsKey("nativeStartUrl")) {
    include(":nativeapp")
}
