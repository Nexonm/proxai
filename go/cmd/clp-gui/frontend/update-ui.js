export function renderUpdate(info, $, t) {
  const busy = ["checking", "downloading", "setting-up", "installing"].includes(info.state);
  const status = {
    idle: t("Check for an update when you are ready."),
    checking: t("Checking for updates…"),
    current: t("You are using the latest available version."),
    incompatible: t("A newer version is available, but it does not support this Mac."),
    unavailable: t("Could not check for updates."),
    available: t("Version {0} is available.", info.version),
    downloading: t("Downloading and verifying the update…"),
    "setting-up": t("Waiting for administrator approval…"),
    installing: t("Installing update…"),
    installed: t("Update installed. Restart Proxai if needed."),
  };
  $("update-status").textContent = (status[info.state] || status.idle) + (info.error ? " " + info.error : "");
  const available = !!info.version && !["installed", "current", "unavailable", "incompatible"].includes(info.state);
  $("update-notes").textContent = info.notes || "";
  $("update-notes").hidden = !available || !info.notes;
  $("update-check").disabled = busy;
  $("update-install-row").hidden = !available;
  $("update-size").textContent = available && info.size ? t("Download: {0} MB", Math.ceil(info.size / 1000000)) : "";
  $("update-approval").hidden = !available;
  $("update-setup").hidden = !available || info.helperReady;
  $("update-install").hidden = !available || !info.helperReady;
  $("update-setup").disabled = busy;
  $("update-install").disabled = busy;
}
