plugins {
    id("com.android.application")
}

// Версию даёт сборка выпуска: -Pversion=1.2.3. Номер растёт вместе с ней, иначе Android не примет обновление.
val appVersion = (findProperty("appVersion") as String?) ?: "0.0.1"
val appVersionCode = appVersion.split('.').map(String::toInt)
    .let { (major, minor, patch) -> major * 1_000_000 + minor * 1_000 + patch }

android {
    namespace = "app.p2call.media"
    compileSdk = 37
    defaultConfig {
        applicationId = "app.p2call.media"
        minSdk = 26
        targetSdk = 36
        versionCode = appVersionCode
        versionName = appVersion
    }
    buildTypes {
        debug { applicationIdSuffix = ".debug" }
        // Подписывает выпуск .github/sign-apk.sh, отдельно от сборки.
        release { isMinifyEnabled = false }
    }
    // Сервер — отдельная программа. Запустить её Android позволяет только из папки библиотек.
    packaging { jniLibs { useLegacyPackaging = true } }
    lint { abortOnError = true }
}
