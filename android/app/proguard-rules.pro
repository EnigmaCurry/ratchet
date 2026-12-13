# Add project specific ProGuard rules here.
# By default, the flags in this file are appended to flags specified
# in $ANDROID_HOME/tools/proguard/proguard-android.txt.

# UnifiedPush connector uses reflection-free Kotlin; nothing extra required.
# Keep OkHttp and androidbrowserhelper defaults (they ship consumer rules).

# OkHttp rule used when shrinking is enabled in the future.
-dontwarn okhttp3.**
-dontwarn okio.**
