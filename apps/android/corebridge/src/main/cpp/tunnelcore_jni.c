/*
 * JNI-шим между ru.gerrockz.kagi.corebridge.TunnelCore и C-API
 * libtunnelcore.so. Компилируется в libkagijni.so скриптом
 * core/scripts/build-android.sh (см. README.md рядом).
 *
 * Конвенции:
 *  - аргументы-строки: GetStringUTFChars/ReleaseStringUTFChars;
 *  - возвращаемые char* ядра: NewStringUTF + freeString (шим освобождает
 *    оригинал сам — Kotlin-стороне ничего освобождать не нужно);
 *  - функции с параметром char** errOut: при непустом errOut бросается
 *    java.lang.IlStateException с текстом ошибки (errOut освобождается).
 */

#include <jni.h>

#include "libtunnelcore.h"

static void throwIllegalState(JNIEnv *env, const char *msg) {
    if (msg == NULL) {
        msg = "unknown tunnelcore error";
    }
    jclass cls = (*env)->FindClass(env, "java/lang/IllegalStateException");
    if (cls == NULL) {
        return;
    }
    (*env)->ThrowNew(env, cls, msg);
    (*env)->DeleteLocalRef(env, cls);
}

/* char* из ядра -> jstring с освобождением оригинала. NULL -> NULL. */
static jstring cstrToJString(JNIEnv *env, char *s) {
    jstring js = NULL;
    if (s != NULL) {
        js = (*env)->NewStringUTF(env, s);
        freeString(s);
    }
    return js;
}

/* Общий путь для функций с errOut: либо результат, либо исключение. */
static jstring resultOrThrow(JNIEnv *env, char *ret, char *err) {
    if (err != NULL) {
        if (ret != NULL) {
            freeString(ret);
        }
        throwIllegalState(env, err);
        freeString(err);
        return NULL;
    }
    return cstrToJString(env, ret);
}

/* NULL только при OOM в JVM — вызывающий код тогда выходит по умолчанию. */
static const char *getUtf(JNIEnv *env, jstring s) {
    if (s == NULL) {
        return NULL;
    }
    return (*env)->GetStringUTFChars(env, s, NULL);
}

static void releaseUtf(JNIEnv *env, jstring s, const char *utf) {
    if (utf != NULL) {
        (*env)->ReleaseStringUTFChars(env, s, utf);
    }
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startAutoTunnel(JNIEnv *env, jobject thiz, jstring payloadJSON) {
    (void)thiz;
    const char *payload = getUtf(env, payloadJSON);
    if (payload == NULL) return NULL;
    char *err = NULL;
    char *ret = startAutoTunnel((char *)payload, &err);
    releaseUtf(env, payloadJSON, payload);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startAwgTunnel(JNIEnv *env, jobject thiz, jstring wrapperJSON) {
    (void)thiz;
    const char *wrapper = getUtf(env, wrapperJSON);
    if (wrapper == NULL) return NULL;
    char *err = NULL;
    char *ret = startAwgTunnel((char *)wrapper, &err);
    releaseUtf(env, wrapperJSON, wrapper);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startAwg(JNIEnv *env, jobject thiz, jstring configJSON) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return NULL;
    char *err = NULL;
    char *ret = startAwg((char *)config, &err);
    releaseUtf(env, configJSON, config);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_stopAwg(JNIEnv *env, jobject thiz) {
    (void)env;
    (void)thiz;
    stopAwg();
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_awgLinkInfo(JNIEnv *env, jobject thiz, jstring linkJSON) {
    (void)thiz;
    const char *link = getUtf(env, linkJSON);
    if (link == NULL) return NULL;
    char *ret = awgLinkInfo((char *)link);
    releaseUtf(env, linkJSON, link);
    return cstrToJString(env, ret);
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startDiagServer(JNIEnv *env, jobject thiz, jint port, jstring token, jstring logPath) {
    (void)thiz;
    const char *tok = getUtf(env, token);
    if (tok == NULL) return NULL;
    const char *path = getUtf(env, logPath);
    if (path == NULL) {
        releaseUtf(env, token, tok);
        return NULL;
    }
    char *err = NULL;
    char *ret = startDiagServer((int)port, (char *)tok, (char *)path, &err);
    releaseUtf(env, token, tok);
    releaseUtf(env, logPath, path);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_setIPv6Block(JNIEnv *env, jobject thiz, jboolean enabled) {
    (void)env;
    (void)thiz;
    setIPv6Block(enabled ? 1 : 0);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_setTunFd(JNIEnv *env, jobject thiz, jint fd) {
    (void)env;
    (void)thiz;
    setTunFd((int)fd);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_setXrayAssetPath(JNIEnv *env, jobject thiz, jstring path) {
    (void)thiz;
    const char *p = getUtf(env, path);
    if (p == NULL) return;
    setXrayAssetPath((char *)p);
    releaseUtf(env, path, p);
}

JNIEXPORT jlong JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_pingConfig(JNIEnv *env, jobject thiz, jstring configJSON, jstring testURL) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return -1;
    const char *url = getUtf(env, testURL);
    if (url == NULL) {
        releaseUtf(env, configJSON, config);
        return -1;
    }
    long long ret = pingConfig((char *)config, (char *)url);
    releaseUtf(env, configJSON, config);
    releaseUtf(env, testURL, url);
    return (jlong)ret;
}

JNIEXPORT jlong JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_pingConfig2(JNIEnv *env, jobject thiz, jstring configJSON, jstring testURL) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return -1;
    const char *url = getUtf(env, testURL);
    if (url == NULL) {
        releaseUtf(env, configJSON, config);
        return -1;
    }
    char *err = NULL;
    long long ret = pingConfig2((char *)config, (char *)url, &err);
    releaseUtf(env, configJSON, config);
    releaseUtf(env, testURL, url);
    if (err != NULL) {
        throwIllegalState(env, err);
        freeString(err);
        return -1;
    }
    return (jlong)ret;
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startXray(JNIEnv *env, jobject thiz, jstring configJSON) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return NULL;
    char *ret = startXray((char *)config);
    releaseUtf(env, configJSON, config);
    return cstrToJString(env, ret);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_stopXray(JNIEnv *env, jobject thiz) {
    (void)env;
    (void)thiz;
    stopXray();
}

JNIEXPORT jboolean JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_xrayRunning(JNIEnv *env, jobject thiz) {
    (void)env;
    (void)thiz;
    return xrayRunning() != 0 ? JNI_TRUE : JNI_FALSE;
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_xrayVersion(JNIEnv *env, jobject thiz) {
    (void)thiz;
    return cstrToJString(env, xrayVersion());
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_coreMemStats(JNIEnv *env, jobject thiz) {
    (void)thiz;
    return cstrToJString(env, coreMemStats());
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_coreTrafficStats(JNIEnv *env, jobject thiz) {
    (void)thiz;
    return cstrToJString(env, coreTrafficStats());
}

/*
 * freeString из Kotlin не нужен: все C-строки освобождаются этим шимом
 * сразу после конвертации в java.lang.String. Объявление оставлено для
 * полноты покрытия C-API; фактического освобождения не выполняет.
 */
JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_freeString(JNIEnv *env, jobject thiz, jstring s) {
    (void)env;
    (void)thiz;
    (void)s;
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startMieruTunnel(JNIEnv *env, jobject thiz, jstring wrapperJSON) {
    (void)thiz;
    const char *wrapper = getUtf(env, wrapperJSON);
    if (wrapper == NULL) return NULL;
    char *err = NULL;
    char *ret = startMieruTunnel((char *)wrapper, &err);
    releaseUtf(env, wrapperJSON, wrapper);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startMieru(JNIEnv *env, jobject thiz, jstring configJSON) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return NULL;
    char *err = NULL;
    char *ret = startMieru((char *)config, &err);
    releaseUtf(env, configJSON, config);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_stopMieru(JNIEnv *env, jobject thiz) {
    (void)env;
    (void)thiz;
    stopMieru();
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startNaiveTunnel(JNIEnv *env, jobject thiz, jstring wrapperJSON) {
    (void)thiz;
    const char *wrapper = getUtf(env, wrapperJSON);
    if (wrapper == NULL) return NULL;
    char *err = NULL;
    char *ret = startNaiveTunnel((char *)wrapper, &err);
    releaseUtf(env, wrapperJSON, wrapper);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startNaive(JNIEnv *env, jobject thiz, jstring configJSON) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return NULL;
    char *err = NULL;
    char *ret = startNaive((char *)config, &err);
    releaseUtf(env, configJSON, config);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_stopNaive(JNIEnv *env, jobject thiz) {
    (void)env;
    (void)thiz;
    stopNaive();
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startOpenFluxTunnel(JNIEnv *env, jobject thiz, jstring wrapperJSON) {
    (void)thiz;
    const char *wrapper = getUtf(env, wrapperJSON);
    if (wrapper == NULL) return NULL;
    char *err = NULL;
    char *ret = startOpenFluxTunnel((char *)wrapper, &err);
    releaseUtf(env, wrapperJSON, wrapper);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_startOpenFlux(JNIEnv *env, jobject thiz, jstring configJSON) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return NULL;
    char *err = NULL;
    char *ret = startOpenFlux((char *)config, &err);
    releaseUtf(env, configJSON, config);
    return resultOrThrow(env, ret, err);
}

JNIEXPORT void JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_stopOpenFlux(JNIEnv *env, jobject thiz) {
    (void)env;
    (void)thiz;
    stopOpenFlux();
}

JNIEXPORT jstring JNICALL
Java_ru_gerrockz_kagi_corebridge_TunnelCore_prepareXrayConfig(JNIEnv *env, jobject thiz, jstring configJSON, jstring optionsJSON) {
    (void)thiz;
    const char *config = getUtf(env, configJSON);
    if (config == NULL) return NULL;
    const char *options = getUtf(env, optionsJSON);
    if (options == NULL) {
        releaseUtf(env, configJSON, config);
        return NULL;
    }
    char *err = NULL;
    char *ret = prepareXrayConfig((char *)config, (char *)options, &err);
    releaseUtf(env, configJSON, config);
    releaseUtf(env, optionsJSON, options);
    return resultOrThrow(env, ret, err);
}
