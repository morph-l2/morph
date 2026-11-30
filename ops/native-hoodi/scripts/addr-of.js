#!/usr/bin/env node
/*
 * addr-of.js — print the address of a private key without putting the key on a command line (it would show up in `ps`).
 * The key comes from the environment (KEY); ethers v5 is loaded from $MORPH_CONTRACTS/node_modules.
 *
 * Usage:  KEY=0x... MORPH_CONTRACTS=/path/to/contracts addr-of.js
 */
const path = require("path");
const contracts = process.env.MORPH_CONTRACTS;
if (!contracts) { console.error("MORPH_CONTRACTS is not set"); process.exit(2); }
let ethers;
try { ethers = require(path.join(contracts, "node_modules", "ethers")); }
catch (e) { console.error("ethers not found under " + contracts + "/node_modules: run scripts/build-all.sh first (it installs the contracts' dependencies)"); process.exit(2); }
if (!process.env.KEY) { console.error("KEY is not set"); process.exit(2); }
try { console.log(new ethers.Wallet(process.env.KEY).address); }
catch (e) { console.error("KEY is not a valid private key"); process.exit(1); }
