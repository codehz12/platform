# Release currently does not enable minification or resource shrinking.
# The @JavascriptInterface methods on NativeBridge must stay reachable if
# minification is enabled later:
#
#   -keepclassmembers class com.platform.pwa.shell.NativeBridge {
#       @android.webkit.JavascriptInterface <methods>;
#   }
