package bashgate

// writerOptions are the tables of the copying and writing programs that have no
// allow-list of their own. An option that is missing here does not ask by
// itself, but the gate then takes every word of the command for the destination
// and the names of the written files for unknown.
var writerOptions = map[string]optionAllowSpec{
	"cp": newOptionSpec(append(copyRules(),
		optionRule{"-r -R --recursive -a --archive", argNone, "everyday: copy a folder"},
		optionRule{"-p", argNone, "everyday: keep mode and times"},
		optionRule{"--preserve", argOptional, "everyday: keep mode and times"},
		optionRule{"--no-preserve", argRequired, "everyday: names attributes, not a file"},
		optionRule{"-L --dereference -P --no-dereference -d -H", argNone, "everyday: how to copy links"},
		optionRule{"-l --link -s --symbolic-link", argNone, "everyday: link in place of copying"},
		optionRule{"--parents", argNone, "everyday: keep the folders of the source"},
		optionRule{"-u", argNone, "everyday: copies less"},
		optionRule{"--update --reflink", argOptional, "everyday: when and how to copy"},
		optionRule{"--sparse", argRequired, "everyday: how to write empty blocks, takes a word"},
		optionRule{"--no-clobber", argNone, "everyday: overwrite nothing"},
		optionRule{"-x --one-file-system", argNone, "everyday: copies less"},
	)...),
	"mv": newOptionSpec(append(copyRules(),
		optionRule{"-u", argNone, "everyday: moves less"},
		optionRule{"--update", argOptional, "everyday: moves less"},
		optionRule{"--no-clobber", argNone, "everyday: overwrite nothing"},
	)...),
	"ln": newOptionSpec(append(copyRules(),
		optionRule{"-s --symbolic", argNone, "everyday: symbolic link"},
		optionRule{"-r --relative", argNone, "everyday: relative link"},
		optionRule{"-L --logical -P --physical", argNone, "everyday: how to link to links"},
	)...),
	"install": newOptionSpec(
		optionRule{"-t --target-directory", argRequired, "everyday: names the folder to write into"},
		optionRule{"-T --no-target-directory", argNone, "everyday: the last word is no folder"},
		optionRule{"-S --suffix", argRequired, "everyday: ending for backups"},
		optionRule{"-b", argNone, "everyday: keep a backup"},
		optionRule{"--backup", argOptional, "everyday: keep a backup"},
		optionRule{"-v --verbose", argNone, "output-only: print file names"},
		optionRule{"--debug", argNone, "output-only: print how files are copied"},
		optionRule{"-d --directory", argNone, "everyday: make folders"},
		optionRule{"-D", argNone, "everyday: make the folders in front"},
		optionRule{"-m --mode", argRequired, "everyday: file mode"},
		optionRule{"-o --owner", argRequired, "everyday: names a user"},
		optionRule{"-g --group", argRequired, "everyday: names a group"},
		optionRule{"-c", argNone, "everyday: ignored"},
		optionRule{"-C --compare", argNone, "everyday: copies less"},
		optionRule{"-p --preserve-timestamps", argNone, "everyday: keep times"},
		optionRule{"-s --strip", argNone, "everyday: strip symbols"},
	),
	"tee": newOptionSpec(
		optionRule{"-a --append", argNone, "everyday: add to the file"},
		optionRule{"-i --ignore-interrupts", argNone, "everyday: ignore interrupts"},
		optionRule{"-p", argNone, "everyday: what to do when a pipe breaks"},
	),
	"patch": newOptionSpec(
		optionRule{"-p --strip", argRequired, "everyday: drops leading folders, takes a number"},
		optionRule{"-i --input", argRequired, "everyday: names the patch"},
		optionRule{"-o --output", argRequired, "everyday: names the file to write"},
		optionRule{"-r --reject-file", argRequired, "everyday: names the file for rejects"},
		optionRule{"-d --directory", argRequired, "everyday: names the folder to write into"},
		optionRule{"-R --reverse -N --forward -f --force -t --batch", argNone, "everyday: how to apply"},
		optionRule{"-E --remove-empty-files", argNone, "everyday: remove empty files"},
		optionRule{"-l --ignore-whitespace", argNone, "everyday: match loosely"},
		optionRule{"-s --quiet --silent --verbose", argNone, "output-only: print less or more"},
		optionRule{"--dry-run", argNone, "read-only: changes nothing"},
	),
	"unzip": newOptionSpec(
		optionRule{"-d", argRequired, "everyday: names the folder to unpack into"},
		optionRule{"-o -n", argNone, "everyday: overwrite or not"},
		optionRule{"-q", argNone, "output-only: print less"},
		optionRule{"-j", argNone, "everyday: drop the folders"},
		optionRule{"-l -t -v", argNone, "read-only: list or test"},
		optionRule{"-p", argNone, "output-only: print the contents"},
		optionRule{"-x", argNone, "everyday: the operands that follow are left out"},
	),
}

// copyRules are the options that cp, mv and ln share.
func copyRules() []optionRule {
	return []optionRule{
		{"-t --target-directory", argRequired, "everyday: names the folder to write into"},
		{"-T --no-target-directory", argNone, "everyday: the last word is no folder"},
		{"-S --suffix", argRequired, "everyday: ending for backups"},
		{"-b", argNone, "everyday: keep a backup"},
		{"--backup", argOptional, "everyday: keep a backup"},
		{"-f --force -i --interactive", argNone, "everyday: overwrite or ask"},
		{"-n", argNone, "everyday: overwrite nothing, or replace a link"},
		{"-v --verbose", argNone, "output-only: print file names"},
	}
}
