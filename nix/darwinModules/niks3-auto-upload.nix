{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.niks3-auto-upload;
  hookPackage = cfg.package.override { postBuildHookSocketPath = cfg.socketPath; };
  # Nix post-build-hook must be a single executable; wrap the subcommand invocation.
  postBuildHookScript = pkgs.writeShellScript "niks3-post-build-hook" ''
    exec ${lib.getExe' hookPackage "niks3-hook"} send "$@"
  '';

  stateDir = "/var/lib/niks3-hook";
  dbPath = "${stateDir}/upload-queue.db";
in
{
  options.services.niks3-auto-upload = {
    enable = lib.mkEnableOption "niks3 automatic upload via post-build-hook";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ../packages/niks3-hook.nix { };
      defaultText = lib.literalExpression "pkgs.callPackage ./niks3-hook.nix { }";
      description = "The niks3-hook package to use.";
    };

    serverUrl = lib.mkOption {
      type = lib.types.str;
      description = "URL of the niks3 server.";
      example = "http://127.0.0.1:5751";
    };

    authTokenFile = lib.mkOption {
      type = lib.types.str;
      description = ''
        Path to a file containing the auth token.
        The file should contain only the token without trailing newlines.
        Use a runtime path (e.g. from sops-nix or agenix), not a Nix store path.
        Must be readable by root (the launchd daemon runs as root).
      '';
      example = "/run/secrets/niks3-auth-token";
    };

    socketPath = lib.mkOption {
      type = lib.types.str;
      default = "${stateDir}/upload-to-cache.sock";
      defaultText = lib.literalExpression ''"''${stateDir}/upload-to-cache.sock"'';
      description = "Path to the unix stream socket, created by the daemon itself.";
    };

    batchSize = lib.mkOption {
      type = lib.types.int;
      default = 50;
      description = "Number of store paths to collect before pushing a batch.";
    };

    idleExitTimeout = lib.mkOption {
      type = lib.types.int;
      default = 0;
      description = ''
        Seconds of idle time before the daemon exits. Set to 0 to disable.
        Defaults to 0 because launchd (KeepAlive) would respawn the daemon anyway.
      '';
    };

    maxConcurrentUploads = lib.mkOption {
      type = lib.types.int;
      default = 30;
      description = "Maximum number of concurrent uploads.";
    };

    verifyS3Integrity = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Verify that objects in database actually exist in S3 before skipping upload.";
    };

    debug = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Enable debug logging.";
    };

    mtls = {
      enable = lib.mkEnableOption "mTLS client authentication against the niks3 server";

      clientCert = lib.mkOption {
        type = lib.types.str;
        description = ''
          Path to the client certificate file.
          Use a runtime path (e.g. from sops-nix or agenix), not a Nix store path.
        '';
        example = "/run/secrets/niks3/client.crt";
      };

      clientKey = lib.mkOption {
        type = lib.types.str;
        description = ''
          Path to the client private key file.
          Use a runtime path (e.g. from sops-nix or agenix), not a Nix store path.
        '';
        example = "/run/secrets/niks3/client.key";
      };

      caCert = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        description = "Path to a CA certificate to verify the server against (optional).";
        example = "/run/secrets/niks3/ca.crt";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = cfg.authTokenFile != "" || cfg.mtls.enable;
        message = "services.niks3-auto-upload requires authTokenFile unless services.niks3-auto-upload.mtls.enable is true.";
      }
    ];
    nix.settings.post-build-hook = toString postBuildHookScript;
    services.niks3-auto-upload.authTokenFile = lib.mkIf cfg.mtls.enable (lib.mkOptionDefault "");

    launchd.daemons.niks3-auto-upload = {
      serviceConfig = {
        # Daemon shells out to `nix path-info`; launchd provides no nix in PATH.
        EnvironmentVariables.PATH = "${config.nix.package}/bin:/usr/bin:/bin";
        EnvironmentVariables.NIX_REMOTE = "daemon";
        EnvironmentVariables.NIX_CONFIG = "store = daemon";

        ProgramArguments =
          let
            idleStr = if cfg.idleExitTimeout == 0 then "0" else "${toString cfg.idleExitTimeout}s";
          in
          [
            # At boot launchd can start the job before the Nix volume is
            # mounted, and it never retries a job whose program is missing.
            "/bin/sh"
            "-c"
            ''/bin/wait4path /nix/store && exec "$@"''
            "niks3-hook"
            (lib.getExe' cfg.package "niks3-hook")
            "serve"
            "--server-url"
            cfg.serverUrl
            "--socket"
            cfg.socketPath
            "--batch-size"
            (toString cfg.batchSize)
            "--idle-exit-timeout"
            idleStr
            "--max-concurrent-uploads"
            (toString cfg.maxConcurrentUploads)
            "--db-path"
            dbPath
          ]
          ++ lib.optional cfg.verifyS3Integrity "--verify-s3-integrity"
          ++ lib.optional cfg.debug "--debug"
          ++ lib.optionals (cfg.authTokenFile != "") [
            "--auth-token-path"
            cfg.authTokenFile
          ]
          ++ lib.optionals cfg.mtls.enable [
            "--client-cert"
            cfg.mtls.clientCert
            "--client-key"
            cfg.mtls.clientKey
          ]
          ++ lib.optionals (cfg.mtls.enable && cfg.mtls.caCert != null) [
            "--ca-cert"
            cfg.mtls.caCert
          ];

        RunAtLoad = true;
        KeepAlive = true;
        StandardOutPath = "/var/log/niks3-auto-upload.log";
        StandardErrorPath = "/var/log/niks3-auto-upload.err";
      };
    };
  };
}
