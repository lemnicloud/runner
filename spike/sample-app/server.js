const fs = require("node:fs");
const express = require("express");

const CONFIG_PATH = "/run/angel/config.json";
let config = JSON.parse(fs.readFileSync(CONFIG_PATH, "utf8"));

process.on("SIGHUP", () => {
  config = JSON.parse(fs.readFileSync(CONFIG_PATH, "utf8"));
  console.log("config reloaded");
});

const app = express();

app.get("/", (req, res) => {
  res.json({
    hello: "angelcloud",
    instance: config.instance,
    greeting: config.values?.greeting ?? null,
    node: process.version,
    rssMB: Math.round(process.memoryUsage().rss / 1048576),
  });
});

app.get("/healthz", (req, res) => res.send("ok"));

app.listen(config.port, "0.0.0.0", () => {
  console.log(`listening on ${config.port}`);
});
