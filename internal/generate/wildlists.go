package generate

// Wild-mode vocabulary. Deliberately esoteric but entirely benign: obscure
// scholarship, deep technical niches, historical curiosities. The point is to
// exercise the search interface with query shapes far outside everyday
// traffic — rare words, dense noun phrases, long multi-clause questions.

var wildTopics = []string{
	"apophatic theology", "mereological nihilism", "Ugaritic cuneiform",
	"Penrose quasicrystal tilings", "hapax legomena", "Voynich manuscript codicology",
	"Antikythera mechanism gearing", "sonoluminescence", "magnetohydrodynamic propulsion",
	"Zermelo-Fraenkel set theory", "sprachbund phenomena", "palimpsest recovery imaging",
	"Byzantine sigillography", "Chladni plate resonance", "myrmecochory",
	"bioluminescent dinoflagellates", "Göbekli Tepe stratigraphy", "combinator calculus reduction",
	"trans-Neptunian resonant objects", "Ainu oral epics", "campanology change ringing",
	"phlogiston theory historiography", "quipu knot numerals", "tardigrade cryptobiosis",
	"Basque hydronymy", "gnomonic projection cartography", "aeolian harp acoustics",
	"isopsephy", "Fibonacci phyllotaxis", "reversible cellular automata",
	"Etruscan haruspicy", "deep-sea chemosynthetic ecosystems", "medieval neume notation",
	"zugzwang endgame theory", "ferrofluid spike instabilities", "Oulipo constrained writing",
	"megalithic archaeoastronomy", "syzygies in homological algebra", "ball lightning eyewitness accounts",
	"carnivorous bromeliads", "Nabataean water engineering", "umami receptor biochemistry",
	"Rongorongo decipherment attempts", "non-Newtonian fluid armor", "Hilbert's tenth problem",
	"katabatic wind dynamics", "illuminated manuscript pigments", "prime gap conjectures",
	"whale fall succession ecology", "Minoan Linear A", "obsidian hydration dating",
	"Tuvan overtone singing", "lichenometry", "the Baghdad battery controversy",
	"stellar nucleosynthesis s-process", "Dead Sea Scroll paleography", "mycorrhizal nutrient trading",
	"antikythera-style planetary gearing", "Polynesian wayfinding star compasses", "endosymbiotic organelle origins",
}

var wildAdjectives = []string{
	"recondite", "apocryphal", "heterodox", "vestigial", "liminal",
	"antediluvian", "arcane", "abstruse", "hermetic", "byzantine",
	"labyrinthine", "esoteric", "occluded", "marginal", "contested",
}

var wildNouns = []string{
	"historiography", "epistemology", "taxonomy", "provenance", "morphology",
	"hermeneutics", "phenomenology", "typology", "etymology", "iconography",
	"stratigraphy", "codicology", "prosopography", "paleography", "ontology",
}

// Wild question scaffolds; %s is replaced with a wild topic. Long, elaborate,
// multi-clause — the shape of a researcher thinking aloud into a search box.
var wildQuestionTemplates = []string{
	"what would it mean for our current understanding of %s if the most widely cited primary sources turned out to be later forgeries and how would scholars even begin to rebuild the field",
	"how do competing schools of thought about %s reconcile their models when the surviving evidence is fragmentary, contested, and scattered across incompatible archival traditions",
	"is there any serious peer-reviewed work connecting %s to broader questions in complexity theory or is that link purely an artifact of popular science writing",
	"why did early twentieth century researchers abandon the study of %s for nearly fifty years and what rediscovery eventually brought it back into mainstream scholarship",
	"what are the least understood open problems in %s that a well-funded interdisciplinary team could plausibly resolve within a decade and why has nobody tried",
	"how would one design a reproducible experiment to test the fringe hypotheses surrounding %s without contaminating the results with the observer expectancy effects that plagued earlier attempts",
	"which untranslated or poorly digitized archival collections are most likely to contain overlooked evidence about %s and what would it take to get them properly catalogued",
	"to what extent is the modern consensus on %s an artifact of which nineteenth century institutions happened to fund the early expeditions rather than of the evidence itself",
	"what do practitioners of %s consistently get wrong according to the small community of specialists who actually publish in the field's flagship journals",
	"if %s had developed under a completely different cultural tradition what alternative theoretical frameworks might have emerged and would they explain the anomalous cases better",
	"what methodological breakthroughs from unrelated disciplines could plausibly be imported into the study of %s and why has cross-pollination been so slow",
	"how reliable are the standard dating techniques used in %s given recent recalibrations and which canonical findings would collapse if the error bars widened",
}

