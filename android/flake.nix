{
  description = "Ratchet Android (Kotlin TWA + UnifiedPush) development shell";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      # Android SDK build-tools are published for x86_64-linux and macOS.
      systems = [
        "x86_64-linux"
        "aarch64-darwin"
        "x86_64-darwin"
      ];

      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system:
          f (import nixpkgs {
            inherit system;
            config = {
              allowUnfree = true;
              android_sdk.accept_license = true;
            };
          }));
    in
    {
      devShells = forAllSystems (pkgs:
        let
          buildToolsVersion = "35.0.0";
          androidComposition = pkgs.androidenv.composeAndroidPackages {
            buildToolsVersions = [ buildToolsVersion "34.0.0" ];
            platformVersions = [ "35" ];
            includeEmulator = false;
            includeSystemImages = false;
            includeNDK = false;
            includeSources = false;
            includeExtras = [ ];
          };
          androidSdk = androidComposition.androidsdk;
          sdkRoot = "${androidSdk}/libexec/android-sdk";
          aapt2Path = "${sdkRoot}/build-tools/${buildToolsVersion}/aapt2";
        in
        {
          default = pkgs.mkShell {
            name = "ratchet-android";

            packages = [
              pkgs.jdk17
              androidSdk
              pkgs.gradle
              pkgs.just
            ];

            JAVA_HOME = pkgs.jdk17.home;
            ANDROID_HOME = sdkRoot;
            ANDROID_SDK_ROOT = sdkRoot;

            # NixOS requires overriding AGP's Maven-downloaded FHS-linked aapt2
            # with the Nix-patched binary from the composed Android SDK.
            GRADLE_OPTS = "-Dorg.gradle.project.android.aapt2FromMavenOverride=${aapt2Path}";

            shellHook = ''
              export PATH="${sdkRoot}/platform-tools:${sdkRoot}/build-tools/${buildToolsVersion}:$PATH"
              echo "Ratchet Android dev shell ready"
              echo "  JAVA_HOME:    $JAVA_HOME"
              echo "  ANDROID_HOME: $ANDROID_HOME"
              echo "  Commands:     ./gradlew test | ./gradlew assembleDebug | ./gradlew assembleRelease"
            '';
          };
        });
    };
}
